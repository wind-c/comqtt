// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2026 wind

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

type retainedQosPublishHook struct {
	HookBase
	mu sync.Mutex
	pk packets.Packet
	ok bool
}

func (h *retainedQosPublishHook) ID() string { return "retained-qos-publish" }

func (h *retainedQosPublishHook) Provides(b byte) bool { return b == OnQosPublish }

func (h *retainedQosPublishHook) OnQosPublish(cl *Client, pk packets.Packet, sent int64, resends int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pk = pk
	h.ok = true
}

func (h *retainedQosPublishHook) packet() (packets.Packet, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pk, h.ok
}

func writePacketWire(t *testing.T, pk packets.Packet) (err error, wire []byte) {
	t.Helper()
	cl, r, w := newTestClient()
	defer cl.Stop(errClientStop)

	done := make(chan error, 1)
	go func() {
		err := cl.WritePacket(pk)
		_ = w.Close()
		done <- err
	}()
	wire, readErr := io.ReadAll(r)
	require.NoError(t, readErr)
	return <-done, wire
}

func TestWritePacketClampsExpiredMessageExpiry(t *testing.T) {
	now := time.Now().Unix()
	err, wire := writePacketWire(t, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 0},
		TopicName:   "a/expired",
		Payload:     []byte("x"),
		Properties:  packets.Properties{MessageExpiryInterval: 1},
		Expiry:      now - 1,
	})
	require.NoError(t, err)
	require.NotEmpty(t, wire)
}

func TestWritePacketExpiredAckStillSent(t *testing.T) {
	now := time.Now().Unix()
	err, wire := writePacketWire(t, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Puback},
		PacketID:    2,
		Expiry:      now - 1,
	})
	require.NoError(t, err)
	require.NotEmpty(t, wire)
	require.Equal(t, byte(packets.Puback), wire[0]>>4)
}

func TestWriteLoopDropsExpiredPublishAndRestoresQuota(t *testing.T) {
	s := newServer()
	cl, r, w := newTestClient()
	cl.Properties.ProtocolVersion = 5
	s.Clients.Add(cl)
	hook := new(oversizedDropHook)
	require.NoError(t, cl.ops.hooks.Add(hook, nil))

	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		_, _ = io.Copy(io.Discard, r)
	}()

	now := time.Now().Unix()
	out, err := s.publishToClient(cl, packets.Subscription{Filter: "a/expired", Qos: 1}, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		TopicName:   "a/expired",
		Payload:     []byte("x"),
		Created:     now - 2,
		Expiry:      now,
		Properties:  packets.Properties{MessageExpiryInterval: 2},
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, ok := cl.State.Inflight.getOutbound(out.PacketID)
		return !ok && len(hook.dropped()) == 1
	}, 2*time.Second, 10*time.Millisecond)
	require.Contains(t, hook.dropped(), out.PacketID)
	require.Equal(t, int32(5), atomic.LoadInt32(&cl.State.Inflight.sendQuota))

	_ = w.Close()
	<-drainDone
}

func TestResendInflightDropsExpiredPublish(t *testing.T) {
	cl, _, _ := newTestClient()
	defer cl.Stop(errClientStop)
	cl.Net.Conn = nil
	hook := new(oversizedDropHook)
	require.NoError(t, cl.ops.hooks.Add(hook, nil))

	now := time.Now().Unix()
	cl.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    7,
		TopicName:   "a/expired",
		Created:     now - 5,
		Expiry:      now - 1,
		Properties:  packets.Properties{MessageExpiryInterval: 1},
	})
	cl.State.Inflight.MarkUnsent(7)
	cl.State.Inflight.ResetSendQuota(5)

	require.NoError(t, cl.ResendInflightMessages(true))
	_, ok := cl.State.Inflight.getOutbound(7)
	require.False(t, ok)
	require.Equal(t, []uint16{7}, hook.dropped())
	require.Equal(t, int32(5), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
}

func TestProcessPacketDrainDropsExpiredPublish(t *testing.T) {
	s := newServer()
	cl, r, w := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.ops.info = s.Info
	cl.State.Inflight.ResetSendQuota(1)
	s.Clients.Add(cl)
	hook := new(oversizedDropHook)
	require.NoError(t, cl.ops.hooks.Add(hook, nil))

	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		_, _ = io.Copy(io.Discard, r)
	}()
	defer func() {
		_ = w.Close()
		<-drainDone
	}()

	now := time.Now().Unix()
	cl.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    1,
		TopicName:   "a/expired",
		Created:     now - 5,
		Expiry:      -1,
		Properties:  packets.Properties{MessageExpiryInterval: 1},
	})
	cl.State.Inflight.MarkUnsent(1)
	cl.State.Inflight.Set(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    2,
		TopicName:   "a/fresh",
		Created:     now,
		Expiry:      -1,
		Properties:  packets.Properties{MessageExpiryInterval: 60},
	})
	cl.State.Inflight.MarkUnsent(2)
	atomic.StoreInt64(&s.Info.Inflight, 2)

	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pingreq},
	}))
	require.Equal(t, []uint16{1}, hook.dropped())
	_, ok := cl.State.Inflight.Get(1)
	require.False(t, ok)
	_, ok = cl.State.Inflight.Get(2)
	require.True(t, ok)
	require.Equal(t, int64(1), atomic.LoadInt64(&s.Info.Inflight))
	require.False(t, cl.State.Inflight.IsUnsent(2))
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
}

func TestRetainedExpiryFiltersInlineAndLive(t *testing.T) {
	now := time.Now().Unix()
	fh := packets.FixedHeader{Type: packets.Publish, Qos: 1, Retain: true}

	t.Run("inline subscribe skips expired retained", func(t *testing.T) {
		s := newServerWithInlineClient()
		expired := packets.Packet{FixedHeader: fh, TopicName: "retained/expired", Payload: []byte("old"), Expiry: now - 1, Properties: packets.Properties{MessageExpiryInterval: 1}}
		fresh := packets.Packet{FixedHeader: fh, TopicName: "retained/fresh", Payload: []byte("new"), Expiry: now + 60, Properties: packets.Properties{MessageExpiryInterval: 60}}
		s.Topics.RetainMessage(expired)
		s.Topics.RetainMessage(fresh)

		got := map[string]string{}
		require.NoError(t, s.Subscribe("retained/#", 1, func(_ *Client, _ packets.Subscription, pk packets.Packet) {
			got[pk.TopicName] = string(pk.Payload)
		}))
		require.Equal(t, map[string]string{"retained/fresh": "new"}, got)
	})

	t.Run("live publish expired before delivery is dropped", func(t *testing.T) {
		s := newServerWithInlineClient()
		var received []string
		require.NoError(t, s.Subscribe("live/#", 1, func(_ *Client, _ packets.Subscription, pk packets.Packet) {
			received = append(received, pk.TopicName)
		}))
		s.PublishToSubscribers(packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish},
			TopicName:   "live/expired",
			Created:     now - 5,
			Properties:  packets.Properties{MessageExpiryInterval: 1},
		}, true)
		s.PublishToSubscribers(packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish},
			TopicName:   "live/fresh",
			Created:     now,
			Properties:  packets.Properties{MessageExpiryInterval: 60},
		}, true)
		require.Equal(t, []string{"live/fresh"}, received)
	})
}

func TestRetainedReplayDoesNotInventMessageExpiryInterval(t *testing.T) {
	s := newServer()
	s.Options.Capabilities.MaximumMessageExpiryInterval = 86400
	hook := new(retainedQosPublishHook)
	require.NoError(t, s.AddHook(hook, nil))

	cl, _, _ := newTestClient()
	defer cl.Stop(errClientStop)
	cl.Net.Conn = nil
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.ResetSendQuota(1)

	now := time.Now().Unix()
	s.retainMessage(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1, Retain: true},
		TopicName:   "retained/no-expiry",
		Payload:     []byte("v"),
		Created:     now,
	})

	stored, ok := s.Topics.Retained.Get("retained/no-expiry")
	require.True(t, ok)
	require.Equal(t, now+86400, stored.Expiry)
	require.Zero(t, stored.Properties.MessageExpiryInterval, "publisher did not set MessageExpiryInterval")

	s.sendRetainedMessagesToClient(cl, packets.Subscription{Filter: "retained/#", Qos: 1}, []packets.Packet{stored})
	got, ok := hook.packet()
	require.True(t, ok)
	require.Zero(t, got.Properties.MessageExpiryInterval, "replay must not invent MessageExpiryInterval")
}

func TestDeleteRetainedIfRechecksCurrentValue(t *testing.T) {
	now := time.Now().Unix()
	index := NewTopicsIndex()
	index.RetainMessage(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Retain: true},
		TopicName:   "a/b",
		Payload:     []byte("v"),
		Expiry:      now - 1,
	})

	require.False(t, index.DeleteRetainedIf("a/b", func(packets.Packet) bool { return false }))
	_, ok := index.Retained.Get("a/b")
	require.True(t, ok)
	require.True(t, index.DeleteRetainedIf("a/b", func(pk packets.Packet) bool { return pk.Expiry <= now }))
	_, ok = index.Retained.Get("a/b")
	require.False(t, ok)
	require.Nil(t, index.root.particles.get("a"))
}
