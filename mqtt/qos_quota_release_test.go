// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package mqtt

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

// startDrainReader pumps the client side of a test connection so broker
// writes complete instead of blocking on the pipe.
func startDrainReader(t *testing.T, r net.Conn) <-chan []byte {
	t.Helper()
	recv := make(chan []byte, 16)
	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				recv <- append([]byte{}, buf[:n]...)
			}
			if err != nil {
				return
			}
		}
	}()
	return recv
}

// TestProcessPubrecErrorReleasesSendQuota proves a PUBREC carrying an error
// reason code ends the server->client QoS 2 flow and releases the send quota
// slot the original PUBLISH consumed. Without the release, a client with
// Receive Maximum = 1 stalls all further QoS delivery after a single reject.
func TestProcessPubrecErrorReleasesSendQuota(t *testing.T) {
	pID := uint16(7)
	s := newServer()
	cl, _, _ := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.ResetSendQuota(1)

	cl.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 2},
		PacketID:    pID,
		TopicName:   "a/b",
	})
	cl.State.Inflight.DecreaseSendQuota() // slot held by the inflight PUBLISH
	atomic.AddInt64(&s.Info.Inflight, 1)

	pk := *packets.TPacketData[packets.Pubrec].Get(packets.TPubrecMqtt5NotAuthorized).Packet
	err := s.processPacket(cl, pk)
	require.NoError(t, err)

	_, ok := cl.State.Inflight.Get(pID)
	require.False(t, ok)
	require.Equal(t, int32(1), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
	require.Equal(t, int64(0), atomic.LoadInt64(&s.Info.Inflight))
}

// TestPublishToClientContinuesAfterPubrecError shows delivery keeps flowing
// after a rejected QoS 2 message when the client's Receive Maximum is 1.
func TestPublishToClientContinuesAfterPubrecError(t *testing.T) {
	s := newServer()
	cl, r, _ := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.ResetSendQuota(1)
	s.Clients.Add(cl)

	recv := startDrainReader(t, r)

	sub := packets.Subscription{Filter: "a/b", Qos: 2}
	mk := func(payload string) packets.Packet {
		return packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 2},
			TopicName:   "a/b",
			Payload:     []byte(payload),
		}
	}

	out1, err := s.publishToClient(cl, sub, mk("one"))
	require.NoError(t, err)
	require.Contains(t, string(<-recv), "one")

	err = s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pubrec},
		PacketID:    out1.PacketID,
		ReasonCode:  packets.ErrNotAuthorized.Code,
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), atomic.LoadInt32(&cl.State.Inflight.sendQuota))

	_, err = s.publishToClient(cl, sub, mk("two"))
	require.NoError(t, err)

	select {
	case b := <-recv:
		require.Contains(t, string(b), "two")
	case <-time.After(2 * time.Second):
		t.Fatal("second publish was not delivered: send quota leaked by the rejected message")
	}
}

// TestProcessPubrelErrorReleasesReceiveQuota proves an error-terminated
// client->server QoS 2 flow releases the receive quota slot it held, so a
// conforming client is not disconnected with ErrReceiveMaximum afterwards.
func TestProcessPubrelErrorReleasesReceiveQuota(t *testing.T) {
	s := newServer()
	cl, r, _ := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.ResetReceiveQuota(1)

	recv := startDrainReader(t, r)

	// client->server QoS 2 publish consumes the only receive slot
	err := s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 2},
		PacketID:    5,
		TopicName:   "a/b",
		Payload:     []byte("in"),
	})
	require.NoError(t, err)
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.receiveQuota))

	// the client ends the flow with an error PUBREL instead of continuing
	err = s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pubrel},
		PacketID:    5,
		ReasonCode:  packets.ErrPacketIdentifierNotFound.Code,
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), atomic.LoadInt32(&cl.State.Inflight.receiveQuota))

	// a follow-up QoS 2 publish must be accepted, not kill the connection
	err = s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 2},
		PacketID:    6,
		TopicName:   "a/b",
		Payload:     []byte("again"),
	})
	require.NoError(t, err)
	require.False(t, cl.Closed())
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.receiveQuota))
	_ = recv
}

// TestClearExpiredInflightsReleasesQuota shows the background expiry sweep
// restores the flow-control slots held by entries it removes, so long-lived
// sessions don't slowly lose their delivery window.
func TestClearExpiredInflightsReleasesQuota(t *testing.T) {
	s := New(nil)
	s.Options.Capabilities.MaximumMessageExpiryInterval = 5

	n := time.Now().Unix()
	cl, _, _ := newTestClient()
	cl.ops.info = s.Info
	cl.State.Inflight.ResetSendQuota(2)
	cl.State.Inflight.ResetReceiveQuota(2)
	cl.State.Inflight.DecreaseSendQuota()
	cl.State.Inflight.DecreaseSendQuota()
	cl.State.Inflight.DecreaseReceiveQuota()
	cl.State.Inflight.DecreaseReceiveQuota()
	// sendQuota == 0, receiveQuota == 0, both maximums == 2

	cl.State.Inflight.Set(packets.Packet{ // unsent publish holds one send slot
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    1, Created: n - 10,
	})
	cl.State.Inflight.MarkUnsent(1)
	cl.State.Inflight.Set(packets.Packet{ // pubrel ack holds one send + one receive slot
		FixedHeader: packets.FixedHeader{Type: packets.Pubrel},
		PacketID:    2, Created: n - 10,
	})
	cl.State.Inflight.Set(packets.Packet{ // pubrec ack holds one receive slot
		FixedHeader: packets.FixedHeader{Type: packets.Pubrec},
		PacketID:    3, Created: n - 10,
	})

	s.Clients.Add(cl)
	s.clearExpiredInflights(n)

	require.Equal(t, 0, cl.State.Inflight.Len())
	require.Equal(t, int32(2), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
	require.Equal(t, int32(2), atomic.LoadInt32(&cl.State.Inflight.receiveQuota))
}

// TestQueuedPublishExpiryDoesNotReleaseSendQuota verifies that expiring a
// PUBLISH queued behind an exhausted receive window does not restore a send
// slot that was never consumed.
func TestQueuedPublishExpiryDoesNotReleaseSendQuota(t *testing.T) {
	s := newServer()
	cl, r, _ := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.ops.info = s.Info
	cl.State.Inflight.ResetSendQuota(1)
	s.Clients.Add(cl)
	recv := startDrainReader(t, r)

	sub := packets.Subscription{Filter: "a/b", Qos: 1}
	mk := func(payload string) packets.Packet {
		return packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
			TopicName:   "a/b",
			Payload:     []byte(payload),
		}
	}

	out1, err := s.publishToClient(cl, sub, mk("one"))
	require.NoError(t, err)
	require.Contains(t, string(<-recv), "one")
	require.Eventually(t, func() bool {
		return !cl.State.Inflight.IsUnsent(out1.PacketID)
	}, 2*time.Second, time.Millisecond, "first publish must be marked sent before expiry sweep")
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota))

	// Quota is exhausted, so this PUBLISH is queued without consuming a slot.
	out2, err := s.publishToClient(cl, sub, mk("two"))
	require.NoError(t, err)
	pk2, ok := cl.State.Inflight.getOutbound(out2.PacketID)
	require.True(t, ok)
	require.Equal(t, int64(-1), pk2.Expiry)
	require.True(t, cl.State.Inflight.IsUnsent(out2.PacketID))
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota))

	// Expire the queued unsent PUBLISH while the first PUBLISH is still in flight.
	s.Options.Capabilities.MaximumMessageExpiryInterval = 0
	s.clearExpiredInflights(1)

	_, ok = cl.State.Inflight.getOutbound(out2.PacketID)
	require.False(t, ok, "queued publish should have expired")
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota),
		"releasing a queued publish that never consumed a send slot must not restore quota")
}
