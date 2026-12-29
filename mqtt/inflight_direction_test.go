// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package mqtt

import (
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

type qosDirectionEvent struct {
	kind    byte
	typ     byte
	inbound bool
}

type qosDirectionHook struct {
	HookBase
	mu     sync.Mutex
	events []qosDirectionEvent
}

func (h *qosDirectionHook) ID() string { return "test-qos-direction" }
func (h *qosDirectionHook) Provides(b byte) bool {
	return b == OnQosPublish || b == OnQosComplete || b == OnQosDropped
}
func (h *qosDirectionHook) add(kind byte, pk packets.Packet) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, qosDirectionEvent{kind: kind, typ: pk.FixedHeader.Type, inbound: pk.Mods.Inbound})
}
func (h *qosDirectionHook) OnQosPublish(cl *Client, pk packets.Packet, sent int64, resends int) {
	h.add(OnQosPublish, pk)
}
func (h *qosDirectionHook) OnQosComplete(cl *Client, pk packets.Packet) {
	h.add(OnQosComplete, pk)
}
func (h *qosDirectionHook) OnQosDropped(cl *Client, pk packets.Packet) {
	h.add(OnQosDropped, pk)
}
func (h *qosDirectionHook) take() []qosDirectionEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := append([]qosDirectionEvent{}, h.events...)
	h.events = nil
	return out
}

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

// #230 follow-up: a client SUBSCRIBE/UNSUBSCRIBE PacketID is independent of
// an outbound server->client flow and must not be rejected as in use.
func TestOutboundPacketIDDoesNotBlockSubscribe(t *testing.T) {
	s := newServer()
	cl, r, w := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.Set(packets.Packet{
		PacketID:    15,
		FixedHeader: packets.FixedHeader{Type: packets.Publish},
	})
	go func() {
		require.NoError(t, s.processPacket(cl, *packets.TPacketData[packets.Subscribe].Get(packets.TSubscribeMqtt5).Packet))
		_ = w.Close()
	}()
	buf, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, packets.TPacketData[packets.Suback].Get(packets.TSubackMqtt5).RawBytes, buf)
}

func TestOutboundPacketIDDoesNotBlockUnsubscribe(t *testing.T) {
	s := newServer()
	cl, r, w := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.Set(packets.Packet{
		PacketID:    15,
		FixedHeader: packets.FixedHeader{Type: packets.Publish},
	})
	s.Topics.Subscribe(cl.ID, packets.Subscription{Filter: "a/b", Qos: 0})
	go func() {
		require.NoError(t, s.processPacket(cl, *packets.TPacketData[packets.Unsubscribe].Get(packets.TUnsubscribeMqtt5).Packet))
		_ = w.Close()
	}()
	buf, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, packets.TPacketData[packets.Unsuback].Get(packets.TUnsubackMqtt5).RawBytes, buf)
}

// #230 follow-up: server-assigned outbound PacketIDs only need to avoid
// existing outbound flows, not client-assigned inbound flows.
func TestNextPacketIDIgnoresInboundPacketID(t *testing.T) {
	cl, _, _ := newTestClient()
	cl.State.packetID = 0
	cl.State.Inflight.Set(packets.Packet{
		PacketID:    1,
		FixedHeader: packets.FixedHeader{Type: packets.Pubrec},
	})
	id, err := cl.NextPacketID()
	require.NoError(t, err)
	require.Equal(t, uint32(1), id)

	cl.State.Inflight.Set(packets.Packet{
		PacketID:    2,
		FixedHeader: packets.FixedHeader{Type: packets.Publish},
	})
	id, err = cl.NextPacketID()
	require.NoError(t, err)
	require.Equal(t, uint32(3), id)
}

// #230 follow-up: storage hooks persist inbound and outbound flows separately
// by using the inbound marker on hook packets.
func TestQosHookDirectionMarkers(t *testing.T) {
	newClient := func(t *testing.T, s *Server) (*Client, *qosDirectionHook) {
		t.Helper()
		hook := new(qosDirectionHook)
		require.NoError(t, s.AddHook(hook, nil))
		cl, r, _ := newTestClient()
		require.NoError(t, cl.ops.hooks.Add(hook, nil))
		go io.Copy(io.Discard, r)
		cl.Properties.ProtocolVersion = 5
		return cl, hook
	}

	t.Run("inbound qos1", func(t *testing.T) {
		s := newServer()
		cl, hook := newClient(t, s)
		pk := *packets.TPacketData[packets.Publish].Get(packets.TPublishQos1).Packet
		require.NoError(t, s.processPublish(cl, pk))
		require.Equal(t, []qosDirectionEvent{
			{kind: OnQosPublish, typ: packets.Puback, inbound: true},
			{kind: OnQosComplete, typ: packets.Puback, inbound: true},
		}, hook.take())
	})

	t.Run("inbound qos2", func(t *testing.T) {
		s := newServer()
		cl, hook := newClient(t, s)
		pk := *packets.TPacketData[packets.Publish].Get(packets.TPublishQos2Mqtt5).Packet
		require.NoError(t, s.processPublish(cl, pk))
		require.NoError(t, s.processPubrel(cl, packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Pubrel},
			PacketID:    pk.PacketID,
		}))
		require.Equal(t, []qosDirectionEvent{
			{kind: OnQosPublish, typ: packets.Pubrec, inbound: true},
			{kind: OnQosComplete, typ: packets.Pubrel, inbound: true},
		}, hook.take())
	})

	t.Run("outbound qos1", func(t *testing.T) {
		s := newServer()
		cl, hook := newClient(t, s)
		cl.State.Inflight.Set(packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish},
			PacketID:    7,
		})
		require.NoError(t, s.processPuback(cl, packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Puback},
			PacketID:    7,
		}))
		require.Equal(t, []qosDirectionEvent{
			{kind: OnQosComplete, typ: packets.Puback, inbound: false},
		}, hook.take())
	})

	t.Run("outbound qos2", func(t *testing.T) {
		s := newServer()
		cl, hook := newClient(t, s)
		cl.State.Inflight.Set(packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Pubrel},
			PacketID:    7,
		})
		require.NoError(t, s.processPubcomp(cl, packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Pubcomp},
			PacketID:    7,
		}))
		require.Equal(t, []qosDirectionEvent{
			{kind: OnQosComplete, typ: packets.Pubcomp, inbound: false},
		}, hook.take())
	})

	t.Run("outbound qos2 pubrec error", func(t *testing.T) {
		s := newServer()
		cl, hook := newClient(t, s)
		cl.State.Inflight.Set(packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish},
			PacketID:    7,
		})
		require.NoError(t, s.processPubrec(cl, packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Pubrec},
			PacketID:    7,
			ReasonCode:  packets.ErrNotAuthorized.Code,
		}))
		require.Equal(t, []qosDirectionEvent{
			{kind: OnQosDropped, typ: packets.Pubrec, inbound: false},
		}, hook.take())
	})
}

func TestQoS2RetryAfterPubrecWrite(t *testing.T) {
	cases := []struct {
		name string
		id   uint16
		fail bool
	}{
		{"write fails, first id", 1, true},
		{"write fails, middle id", 32768, true},
		{"write fails, last id", 65535, true},
		{"pubrec written before disconnect", 7, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newServer()
			hook := new(publishCountHook)
			require.NoError(t, s.AddHook(hook, nil))

			sub, subReader, _ := newTestClient()
			defer sub.Stop(nil)
			defer subReader.Close()
			sub.ID = "subscriber"
			s.Clients.Add(sub)
			s.Topics.Subscribe(sub.ID, packets.Subscription{Filter: "qos/retry", Qos: 1})
			deliveries := startDrainReader(t, subReader)

			pub, pubReader, pubWriter := newTestClient()
			defer pub.Stop(nil)
			defer pubReader.Close()
			pub.Properties.ProtocolVersion = 5
			s.Clients.Add(pub)

			pk := packets.Packet{
				FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 2},
				PacketID:    tc.id,
				TopicName:   "qos/retry",
				Payload:     []byte("delivery-246"),
			}
			if tc.fail {
				require.NoError(t, pubWriter.Close())
			} else {
				go io.Copy(io.Discard, pubReader)
			}
			err := s.processPublish(pub, pk)
			if tc.fail {
				require.ErrorIs(t, err, io.ErrClosedPipe)
			} else {
				require.NoError(t, err)
			}
			pub.Stop(nil)

			resumed, resumedReader, _ := newTestClient()
			defer resumed.Stop(nil)
			defer resumedReader.Close()
			resumed.Properties.ProtocolVersion = 5
			require.True(t, s.inheritClientSession(packets.Packet{
				Connect: packets.ConnectParams{ClientIdentifier: pub.ID},
			}, resumed))
			acks := startDrainReader(t, resumedReader)

			dup := pk
			dup.FixedHeader.Dup = true
			require.NoError(t, s.processPublish(resumed, dup))
			require.Equal(t, []byte{packets.Pubrec << 4, 2, byte(tc.id >> 8), byte(tc.id)}, <-acks)
			require.NoError(t, s.processPubrel(resumed, packets.Packet{
				FixedHeader: packets.FixedHeader{Type: packets.Pubrel}, PacketID: tc.id,
			}))
			require.Equal(t, []byte{packets.Pubcomp << 4, 2, byte(tc.id >> 8), byte(tc.id)}, <-acks)

			select {
			case b := <-deliveries:
				require.Contains(t, string(b), "delivery-246")
			case <-time.After(2 * time.Second):
				t.Fatal("subscriber did not receive the publish")
			}
			require.Equal(t, int32(1), hook.n.Load(), "retry must not publish twice")
			_, ok := resumed.State.Inflight.getInbound(tc.id)
			require.False(t, ok, "PUBREL must finish the inbound flow")
		})
	}
}

func TestQoS1AckWriteFailureStillReturnsWithoutPublishing(t *testing.T) {
	s := newServer()
	hook := new(publishCountHook)
	require.NoError(t, s.AddHook(hook, nil))
	pub, reader, writer := newTestClient()
	defer pub.Stop(nil)
	defer reader.Close()
	require.NoError(t, writer.Close())
	err := s.processPublish(pub, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID: 1, TopicName: "qos/retry", Payload: []byte("not delivered"),
	})
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.Equal(t, int32(0), hook.n.Load())
}
