// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package mqtt

import (
	"io"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

type publishCountHook struct {
	HookBase
	n atomic.Int32
}

func (h *publishCountHook) ID() string                                { return "test-publish-count" }
func (h *publishCountHook) Provides(b byte) bool                      { return b == OnPublished }
func (h *publishCountHook) OnPublished(cl *Client, pk packets.Packet) { h.n.Add(1) }

// #230: inbound and outbound packet identifiers are independent namespaces,
// so the same PacketID must be able to hold both states at once.
func TestInflightDirectionalMaps(t *testing.T) {
	inf := NewInflights()
	require.True(t, inf.Set(packets.Packet{PacketID: 3, FixedHeader: packets.FixedHeader{Type: packets.Publish}}))
	require.True(t, inf.Set(packets.Packet{PacketID: 3, FixedHeader: packets.FixedHeader{Type: packets.Pubrec}}))
	require.Equal(t, 2, inf.Len())
	_, ok := inf.getOutbound(3)
	require.True(t, ok)
	_, ok = inf.getInbound(3)
	require.True(t, ok)
	require.Len(t, inf.GetAll(false), 2)

	clone := inf.Clone()
	require.Equal(t, 2, clone.Len())
	_, ok = clone.getOutbound(3)
	require.True(t, ok)
	_, ok = clone.getInbound(3)
	require.True(t, ok)

	require.True(t, inf.deleteInbound(3))
	_, ok = inf.getOutbound(3)
	require.True(t, ok, "deleting inbound ack must keep outbound flow")
	require.True(t, inf.deleteOutbound(3))
	require.Equal(t, 0, inf.Len())

	// deletePacket routes by packet type and must not remove the opposite
	// direction sharing the same PacketID.
	require.True(t, inf.Set(packets.Packet{PacketID: 4, FixedHeader: packets.FixedHeader{Type: packets.Publish}}))
	require.True(t, inf.Set(packets.Packet{PacketID: 4, FixedHeader: packets.FixedHeader{Type: packets.Pubrec}}))
	require.True(t, inf.deletePacket(packets.Packet{PacketID: 4, FixedHeader: packets.FixedHeader{Type: packets.Pubrec}}))
	_, ok = inf.getOutbound(4)
	require.True(t, ok)
	_, ok = inf.getInbound(4)
	require.False(t, ok)
	require.True(t, inf.deletePacket(packets.Packet{PacketID: 4, FixedHeader: packets.FixedHeader{Type: packets.Publish}}))
	require.Equal(t, 0, inf.Len())
}

// #230: a server->client QoS2 flow and a client->server QoS2 flow can use the
// same PacketID. PUBCOMP must end only the outbound flow, and a duplicate
// PUBLISH before PUBREL must be acknowledged without re-delivery.
func TestBidirectionalQoS2SamePacketIDAndDuplicate(t *testing.T) {
	s := newServer()
	hook := new(publishCountHook)
	require.NoError(t, s.AddHook(hook, nil))

	cl, r, _ := newTestClient()
	go io.Copy(io.Discard, r)
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.ResetSendQuota(2)
	cl.State.Inflight.ResetReceiveQuota(2)

	// Outbound QoS2 flow with PacketID 7 reaches the PUBREL phase.
	cl.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 2},
		PacketID:    7,
		TopicName:   "a/b",
	})
	atomic.AddInt64(&s.Info.Inflight, 1)
	cl.State.Inflight.DecreaseSendQuota()
	require.NoError(t, s.processPubrec(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pubrec},
		PacketID:    7,
	}))
	out, ok := cl.State.Inflight.getOutbound(7)
	require.True(t, ok)
	require.Equal(t, packets.Pubrel, out.FixedHeader.Type)

	// Inbound QoS2 PUBLISH may use the same PacketID (separate namespace).
	inbound := *packets.TPacketData[packets.Publish].Get(packets.TPublishQos2Mqtt5).Packet
	inbound.PacketID = 7
	require.NoError(t, s.processPublish(cl, inbound))
	require.Equal(t, int32(1), hook.n.Load())
	_, ok = cl.State.Inflight.getInbound(7)
	require.True(t, ok)
	out, ok = cl.State.Inflight.getOutbound(7)
	require.True(t, ok, "inbound PUBLISH must not replace outbound PUBREL")

	// PUBCOMP ends only the outbound flow.
	require.NoError(t, s.processPubcomp(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pubcomp},
		PacketID:    7,
	}))
	_, ok = cl.State.Inflight.getOutbound(7)
	require.False(t, ok)
	_, ok = cl.State.Inflight.getInbound(7)
	require.True(t, ok, "PUBCOMP must not delete inbound QoS2 state")

	// Duplicate PUBLISH before PUBREL: acknowledge again, do not re-deliver or
	// take receive quota again.
	quota := atomic.LoadInt32(&cl.State.Inflight.receiveQuota)
	dup := inbound
	dup.FixedHeader.Dup = true
	require.NoError(t, s.processPublish(cl, dup))
	require.Equal(t, int32(1), hook.n.Load(), "duplicate PUBLISH must not be delivered twice")
	require.Equal(t, quota, atomic.LoadInt32(&cl.State.Inflight.receiveQuota))

	// PUBREL completes the inbound flow and clears only inbound state.
	require.NoError(t, s.processPubrel(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pubrel},
		PacketID:    7,
	}))
	_, ok = cl.State.Inflight.getInbound(7)
	require.False(t, ok)
}

// #230 related: unknown PUBCOMP must not inflate quotas or touch inbound
// state sharing the same PacketID.
func TestProcessPubcompUnknownDoesNotInflateQuota(t *testing.T) {
	s := newServer()
	cl, _, _ := newTestClient()
	cl.State.Inflight.ResetSendQuota(2)
	cl.State.Inflight.ResetReceiveQuota(2)
	cl.State.Inflight.DecreaseSendQuota()
	cl.State.Inflight.DecreaseReceiveQuota()

	cl.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pubrec},
		PacketID:    5,
	})
	require.NoError(t, s.processPubcomp(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pubcomp},
		PacketID:    5,
	}))
	require.Equal(t, int32(1), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
	require.Equal(t, int32(1), atomic.LoadInt32(&cl.State.Inflight.receiveQuota))
	_, ok := cl.State.Inflight.getInbound(5)
	require.True(t, ok, "PUBCOMP must not touch inbound state")
}

// #230: an inbound QoS1 PUBLISH using the same PacketID as an outbound flow
// must not delete the outbound flow.
func TestInboundQoS1KeepsOutboundSameID(t *testing.T) {
	s := newServer()
	hook := new(publishCountHook)
	require.NoError(t, s.AddHook(hook, nil))

	cl, r, _ := newTestClient()
	go io.Copy(io.Discard, r)
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    9,
		TopicName:   "a/b",
	})
	inbound := *packets.TPacketData[packets.Publish].Get(packets.TPublishQos1).Packet
	inbound.PacketID = 9
	require.NoError(t, s.processPublish(cl, inbound))
	require.Equal(t, int32(1), hook.n.Load())
	out, ok := cl.State.Inflight.getOutbound(9)
	require.True(t, ok)
	require.Equal(t, packets.Publish, out.FixedHeader.Type)
	_, ok = cl.State.Inflight.getInbound(9)
	require.False(t, ok)
	require.NoError(t, s.processPuback(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Puback},
		PacketID:    9,
	}))
}
