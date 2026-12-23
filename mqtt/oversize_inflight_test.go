// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package mqtt

import (
	"bytes"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

type oversizedDropHook struct {
	HookBase
	mu  sync.Mutex
	ids []uint16
}

func (h *oversizedDropHook) ID() string { return "oversized-drop" }

func (h *oversizedDropHook) Provides(b byte) bool { return b == OnQosDropped }

func (h *oversizedDropHook) OnQosDropped(cl *Client, pk packets.Packet) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ids = append(h.ids, pk.PacketID)
}

func (h *oversizedDropHook) dropped() []uint16 {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]uint16, len(h.ids))
	copy(out, h.ids)
	return out
}

// #223: resuming a session with a smaller Maximum Packet Size must discard an
// oversized queued PUBLISH and continue delivering the rest of the queue.
func TestResendInflightMessagesDiscardsOversizedPacket(t *testing.T) {
	s := newServer()
	cl, r, w := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Props.MaximumPacketSize = 30
	cl.ops.info = s.Info
	atomic.StoreInt64(&s.Info.Inflight, 2)

	hook := new(oversizedDropHook)
	require.NoError(t, cl.ops.hooks.Add(hook, nil))

	large := packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    1,
		TopicName:   "a/b/c",
		Payload:     bytes.Repeat([]byte("x"), 100),
		Created:     1,
	}
	small := packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    2,
		TopicName:   "a/b/c",
		Payload:     []byte("ok"),
		Created:     2,
	}
	cl.State.Inflight.Set(large)
	cl.State.Inflight.MarkUnsent(large.PacketID)
	cl.State.Inflight.Set(small)
	cl.State.Inflight.MarkUnsent(small.PacketID)

	var got bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(&got, r)
	}()

	require.NoError(t, cl.ResendInflightMessages(true))
	_ = w.Close()
	<-readDone

	_, ok := cl.State.Inflight.Get(large.PacketID)
	require.False(t, ok, "oversized packet must be discarded")
	_, ok = cl.State.Inflight.Get(small.PacketID)
	require.True(t, ok, "following packet must remain in-flight")
	require.Equal(t, []uint16{large.PacketID}, hook.dropped())
	require.Equal(t, int64(1), atomic.LoadInt64(&s.Info.Inflight))
	require.Equal(t, int32(4), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
	require.Contains(t, got.String(), "ok")
	require.NotContains(t, got.String(), "xxxx")
}

// #223: the live write path must also discard an oversized PUBLISH instead of
// leaving it queued in the session for a later resume.
func TestWriteLoopDiscardsOversizedPublish(t *testing.T) {
	s := newServer()
	cl, _, _ := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Props.MaximumPacketSize = 20
	cl.ops.info = s.Info
	s.Clients.Add(cl)

	hook := new(oversizedDropHook)
	require.NoError(t, cl.ops.hooks.Add(hook, nil))

	pk := packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		TopicName:   "a/b/c",
		Payload:     bytes.Repeat([]byte("x"), 100),
	}
	out, err := s.publishToClient(cl, packets.Subscription{Filter: "a/b/c", Qos: 1}, pk)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, ok := cl.State.Inflight.Get(out.PacketID)
		return !ok
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, []uint16{out.PacketID}, hook.dropped())
	require.Equal(t, int64(0), atomic.LoadInt64(&s.Info.Inflight))
	require.Equal(t, int32(5), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
}

// #223: packets drained from the quota queue must also be discarded on
// ErrPacketTooLarge without consuming the send quota.
func TestProcessPacketDrainDiscardsOversizedPublish(t *testing.T) {
	s := newServer()
	cl, _, _ := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Props.MaximumPacketSize = 1
	cl.ops.info = s.Info
	atomic.StoreInt64(&s.Info.Inflight, 1)

	hook := new(oversizedDropHook)
	require.NoError(t, cl.ops.hooks.Add(hook, nil))

	queued := packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    1,
		TopicName:   "a/b",
		Payload:     []byte("x"),
		Expiry:      -1,
	}
	cl.State.Inflight.Set(queued)
	cl.State.Inflight.MarkUnsent(queued.PacketID)
	cl.State.Inflight.ResetSendQuota(1)

	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Puback},
		PacketID:    99,
	}))

	_, ok := cl.State.Inflight.Get(queued.PacketID)
	require.False(t, ok)
	require.Equal(t, []uint16{queued.PacketID}, hook.dropped())
	require.Equal(t, int64(0), atomic.LoadInt64(&s.Info.Inflight))
	require.Equal(t, int32(1), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
}

// #223 follow-up: after ACKing m1, the drain path must skip a discarded
// oversized m2 and immediately transmit m3 in the same processPacket call,
// without waiting for another inbound packet.
func TestProcessPacketDrainSkipsDiscardedOversizeToNext(t *testing.T) {
	s := newServer()
	cl, r, w := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Props.MaximumPacketSize = 30
	cl.ops.info = s.Info
	atomic.StoreInt64(&s.Info.Inflight, 3)

	hook := new(oversizedDropHook)
	require.NoError(t, cl.ops.hooks.Add(hook, nil))

	small := func(id uint16, payload string, created int64) packets.Packet {
		return packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
			PacketID:    id,
			TopicName:   "a/b",
			Payload:     []byte(payload),
			Created:     created,
			Expiry:      -1,
		}
	}
	m1 := small(1, "one", 1)
	m2 := packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    2,
		TopicName:   "a/b",
		Payload:     bytes.Repeat([]byte("x"), 100),
		Created:     2,
		Expiry:      -1,
	}
	m3 := small(3, "three", 3)
	for _, pk := range []packets.Packet{m1, m2, m3} {
		cl.State.Inflight.Set(pk)
		cl.State.Inflight.MarkUnsent(pk.PacketID)
	}
	cl.State.Inflight.ResetSendQuota(1)

	var got bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(&got, r)
	}()

	// Quota allows m1 to drain (one successful send per processPacket).
	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Puback},
		PacketID:    99,
	}))
	_, ok := cl.State.Inflight.Get(m1.PacketID)
	require.True(t, ok)
	require.False(t, cl.State.Inflight.IsUnsent(m1.PacketID))
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota))

	// ACK m1 frees one slot: m2 is discarded and m3 is transmitted immediately.
	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Puback},
		PacketID:    m1.PacketID,
	}))
	_ = w.Close()
	<-readDone

	_, ok = cl.State.Inflight.Get(m1.PacketID)
	require.False(t, ok, "acked m1 must be removed")
	_, ok = cl.State.Inflight.Get(m2.PacketID)
	require.False(t, ok, "oversized m2 must be discarded")
	_, ok = cl.State.Inflight.Get(m3.PacketID)
	require.True(t, ok, "m3 must remain in-flight")
	require.False(t, cl.State.Inflight.IsUnsent(m3.PacketID), "m3 must have been sent")
	require.Equal(t, []uint16{m2.PacketID}, hook.dropped())
	require.Equal(t, int64(1), atomic.LoadInt64(&s.Info.Inflight))
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota))

	require.Contains(t, got.String(), "one")
	require.Contains(t, got.String(), "three")
	require.NotContains(t, got.String(), "xxxx")
}

// #223/#230: discarding an oversized packet must only delete the entry in its
// own direction namespace, not an inbound/outbound flow sharing the PacketID.
func TestDiscardOversizedPacketPreservesOppositeDirectionSameID(t *testing.T) {
	newState := func(t *testing.T) (*Server, *Client, *oversizedDropHook) {
		t.Helper()
		s := newServer()
		cl, _, _ := newTestClient()
		cl.ops.info = s.Info
		hook := new(oversizedDropHook)
		require.NoError(t, cl.ops.hooks.Add(hook, nil))
		return s, cl, hook
	}
	out := packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    1,
		TopicName:   "a/b",
		Payload:     bytes.Repeat([]byte("x"), 100),
	}
	in := packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pubrec},
		PacketID:    1,
	}

	t.Run("outbound discard keeps inbound", func(t *testing.T) {
		s, cl, hook := newState(t)
		atomic.StoreInt64(&s.Info.Inflight, 2)
		cl.State.Inflight.Set(out)
		cl.State.Inflight.Set(in)

		cl.discardOversizedPacket(out, false)

		_, ok := cl.State.Inflight.getOutbound(1)
		require.False(t, ok)
		got, ok := cl.State.Inflight.getInbound(1)
		require.True(t, ok)
		require.Equal(t, packets.Pubrec, got.FixedHeader.Type)
		require.Equal(t, []uint16{1}, hook.dropped())
		require.Equal(t, int64(1), atomic.LoadInt64(&s.Info.Inflight))
	})

	t.Run("inbound discard keeps outbound", func(t *testing.T) {
		s, cl, hook := newState(t)
		atomic.StoreInt64(&s.Info.Inflight, 2)
		cl.State.Inflight.Set(out)
		cl.State.Inflight.Set(in)

		cl.discardOversizedPacket(in, false)

		_, ok := cl.State.Inflight.getInbound(1)
		require.False(t, ok)
		got, ok := cl.State.Inflight.getOutbound(1)
		require.True(t, ok)
		require.Equal(t, packets.Publish, got.FixedHeader.Type)
		require.Equal(t, []uint16{1}, hook.dropped())
		require.Equal(t, int64(1), atomic.LoadInt64(&s.Info.Inflight))
	})
}
