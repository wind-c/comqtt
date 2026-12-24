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

func runWritePacket(t *testing.T, pk packets.Packet) (written, dropped bool, err error, wire []byte) {
	t.Helper()
	cl, r, w := newTestClient()
	defer cl.Stop(errClientStop)

	type result struct {
		written bool
		dropped bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		written, dropped, err := cl.writePacket(pk)
		_ = w.Close()
		done <- result{written, dropped, err}
	}()
	wire, readErr := io.ReadAll(r)
	require.NoError(t, readErr)
	res := <-done
	return res.written, res.dropped, res.err, wire
}

func TestWritePacketExpiredPublishBoundary(t *testing.T) {
	now := time.Now().Unix()

	t.Run("expired publish with explicit expiry is dropped", func(t *testing.T) {
		written, dropped, err, wire := runWritePacket(t, packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
			PacketID:    1,
			TopicName:   "a/expired",
			Payload:     []byte("x"),
			Properties:  packets.Properties{MessageExpiryInterval: 1},
			Expiry:      now - 1,
		})
		require.NoError(t, err)
		require.False(t, written)
		require.True(t, dropped)
		require.Empty(t, wire)
	})

	t.Run("ack with expiry is still sent", func(t *testing.T) {
		written, dropped, err, wire := runWritePacket(t, packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Puback},
			PacketID:    2,
			Expiry:      now - 1,
		})
		require.NoError(t, err)
		require.True(t, written)
		require.False(t, dropped)
		require.NotEmpty(t, wire)
		require.Equal(t, byte(packets.Puback), wire[0]>>4)
	})

	t.Run("publish without explicit expiry is not dropped", func(t *testing.T) {
		written, dropped, err, wire := runWritePacket(t, packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 0},
			TopicName:   "a/no-expiry",
			Payload:     []byte("x"),
			Expiry:      now - 1,
		})
		require.NoError(t, err)
		require.True(t, written)
		require.False(t, dropped)
		require.NotEmpty(t, wire)
		require.Equal(t, byte(packets.Publish), wire[0]>>4)
	})
}

func TestDiscardExpiredPublishQuotaAndInflight(t *testing.T) {
	newClientWithInflight := func(t *testing.T) *Client {
		t.Helper()
		cl, _, _ := newTestClient()
		cl.State.Inflight.ResetSendQuota(4)
		cl.State.Inflight.Set(packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
			PacketID:    7,
			Expiry:      time.Now().Unix() - 1,
		})
		cl.State.Inflight.Set(packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Puback},
			PacketID:    7,
		})
		atomic.StoreInt64(&cl.ops.info.Inflight, 1)
		return cl
	}

	expired := packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		PacketID:    7,
	}

	t.Run("restores quota when caller consumed it", func(t *testing.T) {
		cl := newClientWithInflight(t)
		defer cl.Stop(errClientStop)
		cl.State.Inflight.DecreaseSendQuota()

		cl.discardExpiredPublish(expired, true)

		_, ok := cl.State.Inflight.getOutbound(7)
		require.False(t, ok)
		_, ok = cl.State.Inflight.getInbound(7)
		require.True(t, ok, "inbound ack with the same id must stay")
		require.Equal(t, int64(0), atomic.LoadInt64(&cl.ops.info.Inflight))
		require.Equal(t, int32(4), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
	})

	t.Run("keeps quota when caller had not consumed it", func(t *testing.T) {
		cl := newClientWithInflight(t)
		defer cl.Stop(errClientStop)
		cl.State.Inflight.DecreaseSendQuota()

		cl.discardExpiredPublish(expired, false)

		_, ok := cl.State.Inflight.getOutbound(7)
		require.False(t, ok)
		require.Equal(t, int64(0), atomic.LoadInt64(&cl.ops.info.Inflight))
		require.Equal(t, int32(3), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
	})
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
