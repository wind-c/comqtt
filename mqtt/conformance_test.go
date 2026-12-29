// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package mqtt

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/wind-c/comqtt/v2/mqtt/hooks/storage"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

type capturingWillHook struct {
	HookBase
	mu   sync.Mutex
	sent []packets.Packet
}

func (h *capturingWillHook) ID() string { return "capturing-will" }

func (h *capturingWillHook) Provides(b byte) bool { return b == OnWillSent }

func (h *capturingWillHook) OnWillSent(cl *Client, pk packets.Packet) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sent = append(h.sent, pk)
}

func (h *capturingWillHook) packets() []packets.Packet {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]packets.Packet, len(h.sent))
	copy(out, h.sent)
	return out
}

type rejectPublishHook struct {
	HookBase
	err error
}

func (h *rejectPublishHook) ID() string { return "reject-publish" }

func (h *rejectPublishHook) Provides(b byte) bool { return b == OnPublish }

func (h *rejectPublishHook) OnPublish(cl *Client, pk packets.Packet) (packets.Packet, error) {
	return pk, h.err
}

func TestOnPublishHookRejectionAckTypeByQoS(t *testing.T) {
	tests := []struct {
		name     string
		pk       *packets.Packet
		wantType byte
	}{
		{"qos1_puback", packets.TPacketData[packets.Publish].Get(packets.TPublishQos1).Packet, packets.Puback},
		{"qos2_pubrec", packets.TPacketData[packets.Publish].Get(packets.TPublishQos2).Packet, packets.Pubrec},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer()
			require.NoError(t, s.AddHook(&rejectPublishHook{err: fmt.Errorf("rejected: %w", packets.ErrNotAuthorized)}, nil))
			require.NoError(t, s.Serve())
			defer s.Close()

			cl, r, w := newTestClient()
			cl.Properties.ProtocolVersion = 5
			s.Clients.Add(cl)

			go func() {
				err := s.processPublish(cl, *tt.pk)
				require.NoError(t, err)
				_ = w.Close()
			}()

			buf, err := io.ReadAll(r)
			require.NoError(t, err)
			require.NotEmpty(t, buf)
			require.Equal(t, tt.wantType, buf[0]>>4)
		})
	}
}

// #204/#205: expiring a session must discard its subscriptions and in-flight
// state so a later reconnect (Clean Start 0 or 1) does not receive messages.
func TestClearExpiredClientsRemovesSessionState(t *testing.T) {
	s := newServer()
	now := time.Now().Unix()

	sub := packets.Subscription{Filter: "session/ghost", Qos: 1}
	cl, _, _ := newTestClient()
	cl.ID = "expired-session"
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Props.SessionExpiryInterval = 1
	cl.Properties.Props.SessionExpiryIntervalFlag = true
	cl.State.disconnected = now - 5
	cl.State.Subscriptions.Add(sub.Filter, sub)
	added, count := s.Topics.Subscribe(cl.ID, sub)
	require.True(t, added)
	require.Equal(t, 1, count)
	cl.State.Inflight.Set(packets.Packet{
		PacketID:    1,
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
	})
	s.Clients.Add(cl)

	s.clearExpiredClients(now)

	_, ok := s.Clients.Get(cl.ID)
	require.False(t, ok, "expired client must be removed")
	require.Empty(t, s.Topics.Subscribers(sub.Filter).Subscriptions, "expired subscriptions must be removed")
	require.Zero(t, cl.State.Subscriptions.Len())
	require.Zero(t, cl.State.Inflight.Len())

	// #205: Clean Start=1 reconnect with the same client id starts fresh.
	fresh, _, _ := newTestClient()
	fresh.Properties.ProtocolVersion = 5
	present := s.inheritClientSession(packets.Packet{
		Connect: packets.ConnectParams{ClientIdentifier: cl.ID, Clean: true},
	}, fresh)
	require.False(t, present)
	require.Empty(t, s.Topics.Subscribers(sub.Filter).Subscriptions)
}

// #206/#207: DISCONNECT reason codes. 0x04 publishes the will, 0x00 discards
// it, and an unassigned reason code is rejected as a protocol error.
func TestProcessDisconnectWillReasonCodes(t *testing.T) {
	t.Run("0x04 publishes will", func(t *testing.T) {
		s := newServer()
		hook := new(capturingWillHook)
		require.NoError(t, s.AddHook(hook, nil))

		cl, _, _ := newTestClient()
		cl.ID = "will-client"
		cl.Properties.ProtocolVersion = 5
		cl.Properties.Will = Will{Flag: 1, TopicName: "will/topic", Payload: []byte("gone")}
		s.Clients.Add(cl)

		err := s.processDisconnect(cl, packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Disconnect},
			ReasonCode:  packets.CodeDisconnectWillMessage.Code,
		})
		require.NoError(t, err)
		sent := hook.packets()
		require.Len(t, sent, 1)
		require.Equal(t, "will/topic", sent[0].TopicName)
		require.Equal(t, []byte("gone"), sent[0].Payload)
	})

	t.Run("0x00 discards will", func(t *testing.T) {
		s := newServer()
		hook := new(capturingWillHook)
		require.NoError(t, s.AddHook(hook, nil))

		cl, _, _ := newTestClient()
		cl.ID = "will-client-normal"
		cl.Properties.ProtocolVersion = 5
		cl.Properties.Will = Will{Flag: 1, TopicName: "will/topic", Payload: []byte("gone")}
		s.Clients.Add(cl)

		err := s.processDisconnect(cl, packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Disconnect},
			ReasonCode:  packets.CodeSuccess.Code,
		})
		require.NoError(t, err)
		require.Empty(t, hook.packets())
	})

	t.Run("0xff is a protocol error", func(t *testing.T) {
		s := newServer()
		hook := new(capturingWillHook)
		require.NoError(t, s.AddHook(hook, nil))

		cl, _, _ := newTestClient()
		cl.ID = "will-client-invalid"
		cl.Properties.ProtocolVersion = 5
		cl.Properties.Will = Will{Flag: 1, TopicName: "will/topic", Payload: []byte("gone")}
		s.Clients.Add(cl)

		err := s.processDisconnect(cl, packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Disconnect},
			ReasonCode:  0xFF,
		})
		require.ErrorIs(t, err, packets.ErrProtocolViolation)
		require.Empty(t, hook.packets(), "the will is published by the read-error path, not as a normal disconnect")
	})
}

// #208: message expiry must not discard a QoS handshake for a PUBLISH that
// has already been transmitted; an unsent queued message must still expire.
func TestClearExpiredInflightsKeepsSentPublish(t *testing.T) {
	s := newServer()
	cl, _, _ := newTestClient()
	cl.ops.info = s.Info
	now := time.Now().Unix()

	sent := packets.Packet{
		PacketID:    1,
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 2},
		Created:     now - 10,
		Expiry:      now - 1,
	}
	unsent := packets.Packet{
		PacketID:    2,
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 2},
		Created:     now - 10,
		Expiry:      now - 1,
	}
	pubrel := packets.Packet{
		PacketID:    3,
		FixedHeader: packets.FixedHeader{Type: packets.Pubrel},
		Created:     now - 10,
		Expiry:      now - 1,
	}
	cl.State.Inflight.Set(sent)
	cl.State.Inflight.Set(unsent)
	cl.State.Inflight.MarkUnsent(unsent.PacketID)
	cl.State.Inflight.Set(pubrel)
	s.Clients.Add(cl)

	s.clearExpiredInflights(now)

	_, ok := cl.State.Inflight.Get(sent.PacketID)
	require.True(t, ok, "sent PUBLISH must survive message expiry")
	_, ok = cl.State.Inflight.Get(unsent.PacketID)
	require.False(t, ok, "unsent PUBLISH must still expire")
	_, ok = cl.State.Inflight.Get(pubrel.PacketID)
	require.False(t, ok, "ordinary expired in-flight state is still removed")
}

// #209: a QoS 2 PUBLISH queued behind Receive Maximum must remain in-flight
// once transmitted so the following PUBREC is answered with PUBREL 0x00.
func TestQueuedQoS2PublishStaysInFlight(t *testing.T) {
	s := newServer()
	cl, _, _ := newTestClient()
	cl.Net.Conn = nil // inspect session state without pipe writes
	cl.Properties.ProtocolVersion = 5

	queued := *packets.TPacketData[packets.Publish].Get(packets.TPublishQos2Mqtt5).Packet
	queued.FixedHeader.Type = packets.Publish
	queued.PacketID = 2
	queued.Expiry = -1
	cl.State.Inflight.Set(queued)
	cl.State.Inflight.MarkUnsent(queued.PacketID)
	cl.State.Inflight.ResetSendQuota(1)

	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pingreq},
	}))

	got, ok := cl.State.Inflight.Get(queued.PacketID)
	require.True(t, ok, "queued PUBLISH must stay in-flight after transmission")
	require.Zero(t, got.Expiry, "queued marker must be cleared")
	require.False(t, cl.State.Inflight.IsUnsent(queued.PacketID))

	require.NoError(t, s.processPubrec(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pubrec},
		PacketID:    queued.PacketID,
		ReasonCode:  packets.CodeSuccess.Code,
	}))
	pubrel, ok := cl.State.Inflight.Get(queued.PacketID)
	require.True(t, ok)
	require.Equal(t, packets.Pubrel, pubrel.FixedHeader.Type)
	require.Equal(t, packets.CodeSuccess.Code, pubrel.ReasonCode)
}

// #210: a Clean Start=0 resume must not re-send retained messages; retained
// messages are delivered only as a result of SUBSCRIBE.
func TestInheritClientSessionDoesNotResendRetained(t *testing.T) {
	s := newServer()
	now := time.Now().Unix()
	retained := packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Retain: true, Qos: 1},
		TopicName:   "resume/retained",
		Payload:     []byte("retained"),
		Created:     now,
		Expiry:      now + 10,
	}
	require.Equal(t, int64(1), s.Topics.RetainMessage(retained))

	sub := packets.Subscription{Filter: retained.TopicName, Qos: 1}
	existing, _, _ := newTestClient()
	existing.ID = "persistent"
	existing.Net.Conn = nil
	existing.Properties.ProtocolVersion = 5
	existing.State.Subscriptions.Add(sub.Filter, sub)
	_, _ = s.Topics.Subscribe(existing.ID, sub)
	s.Clients.Add(existing)

	cl, _, _ := newTestClient()
	cl.ID = existing.ID
	cl.Net.Conn = nil
	cl.Properties.ProtocolVersion = 5

	present := s.inheritClientSession(packets.Packet{
		Connect: packets.ConnectParams{ClientIdentifier: existing.ID},
	}, cl)
	require.True(t, present)
	require.Zero(t, cl.State.Inflight.Len(), "retained messages must not be re-sent on session resume")
}

// #211: the first delivery of an offline-queued PUBLISH must carry DUP=0.
func TestResendInflightFirstDeliveryDupZero(t *testing.T) {
	s := newServer()
	old, _, _ := newTestClient()
	old.Net.Conn = nil
	old.Properties.ProtocolVersion = 5

	pk := *packets.TPacketData[packets.Publish].Get(packets.TPublishQos1).Packet
	sub := packets.Subscription{Filter: pk.TopicName, Qos: pk.FixedHeader.Qos}
	_, err := s.publishToClient(old, sub, pk)
	require.ErrorIs(t, err, packets.CodeDisconnect)
	require.Equal(t, 1, old.State.Inflight.Len())

	var pid uint16
	for _, p := range old.State.Inflight.GetAll(false) {
		pid = p.PacketID
	}
	require.True(t, old.State.Inflight.IsUnsent(pid))

	cl, r, w := newTestClient()
	cl.Properties.ProtocolVersion = 4
	cl.State.Inflight = old.State.Inflight.Clone()

	go func() {
		require.NoError(t, cl.ResendInflightMessages(true))
		_ = w.Close()
	}()
	buf, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, byte(packets.Publish<<4|1<<1), buf[0], "first delivery must have DUP=0")
	require.Contains(t, string(buf), pk.TopicName)
	require.Contains(t, string(buf), string(pk.Payload))
	require.Equal(t, pid, binary.BigEndian.Uint16(buf[9:11]))
	require.False(t, cl.State.Inflight.IsUnsent(pid))

	// A second resend is a retransmission and carries DUP=1.
	cl2, r2, w2 := newTestClient()
	cl2.Properties.ProtocolVersion = 4
	cl2.State.Inflight = cl.State.Inflight.Clone()
	go func() {
		require.NoError(t, cl2.ResendInflightMessages(true))
		_ = w2.Close()
	}()
	buf2, err := io.ReadAll(r2)
	require.NoError(t, err)
	require.Equal(t, byte(packets.Publish<<4|1<<1|1<<3), buf2[0], "retransmission must have DUP=1")
}

// #212: retained messages must keep their expiry deadline when stored and
// when restored from storage.
func TestRetainedMessageExpiryStored(t *testing.T) {
	s := newServer()
	cl, _, _ := newTestClient()
	cl.Net.Conn = nil
	pk := packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Retain: true, Qos: 1},
		TopicName:   "retained/exp",
		Payload:     []byte("x"),
		Created:     1000,
		Properties:  packets.Properties{MessageExpiryInterval: 10},
	}
	s.retainMessage(cl, pk)
	got, ok := s.Topics.Retained.Get(pk.TopicName)
	require.True(t, ok)
	require.Equal(t, int64(1010), got.Expiry)

	s2 := newServer()
	s2.loadRetained([]storage.Message{{
		TopicName:   "retained/load",
		Payload:     []byte("y"),
		Created:     2000,
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Retain: true},
		Properties:  storage.MessageProperties{MessageExpiryInterval: 20},
	}})
	got, ok = s2.Topics.Retained.Get("retained/load")
	require.True(t, ok)
	require.Equal(t, int64(2020), got.Expiry)
}

// #213: resending in-flight messages on resume must respect Receive Maximum.
func TestResendInflightRespectsSendQuota(t *testing.T) {
	s := newServer()
	cl, _, _ := newTestClient()
	cl.Net.Conn = nil
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.ResetSendQuota(1)

	for id := uint16(1); id <= 3; id++ {
		cl.State.Inflight.Set(packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
			PacketID:    id,
			TopicName:   "a/b",
			Payload:     []byte("x"),
		})
		cl.State.Inflight.MarkUnsent(id)
	}

	require.NoError(t, cl.ResendInflightMessages(true))
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
	require.False(t, cl.State.Inflight.IsUnsent(1))
	require.True(t, cl.State.Inflight.IsUnsent(2))
	require.True(t, cl.State.Inflight.IsUnsent(3))
	pk2, _ := cl.State.Inflight.Get(2)
	require.Equal(t, int64(-1), pk2.Expiry)
	pk3, _ := cl.State.Inflight.Get(3)
	require.Equal(t, int64(-1), pk3.Expiry)
	require.Equal(t, 3, cl.State.Inflight.Len())

	// A freed slot drains exactly one queued PUBLISH.
	cl.State.Inflight.IncreaseSendQuota()
	require.NoError(t, s.processPacket(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Pingreq},
	}))
	require.False(t, cl.State.Inflight.IsUnsent(2))
	require.True(t, cl.State.Inflight.IsUnsent(3))
	pk2, _ = cl.State.Inflight.Get(2)
	require.Zero(t, pk2.Expiry)
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
}

// #214: CONNACK must advertise the Topic Alias Maximum the server accepts.
func TestSendConnackAdvertisesTopicAliasMaximum(t *testing.T) {
	for _, tc := range []struct {
		name     string
		max      uint16
		expected uint16
	}{
		{name: "non-zero", max: 5, expected: 5},
		{name: "disabled", max: 0, expected: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newServer()
			s.Options.Capabilities.TopicAliasMaximum = tc.max
			cl, r, w := newTestClient()
			cl.Properties.ProtocolVersion = 5

			done := make(chan error, 1)
			go func() {
				done <- s.SendConnack(cl, packets.CodeSuccess, false, nil)
				_ = w.Close()
			}()
			buf, err := io.ReadAll(r)
			require.NoError(t, err)
			require.NoError(t, <-done)

			pk := packets.Packet{
				FixedHeader:     packets.FixedHeader{Type: packets.Connack},
				ProtocolVersion: 5,
			}
			require.NoError(t, pk.ConnackDecode(buf[2:]))
			require.Equal(t, tc.expected, pk.Properties.TopicAliasMaximum)
		})
	}
}

// #215: retained messages delivered from a subscription must carry the
// SUBSCRIBE packet's Subscription Identifier.
func TestPublishToClientIncludesSingleSubscriptionIdentifier(t *testing.T) {
	s := newServer()
	cl, _, _ := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.Net.Conn = nil

	pk := packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
		TopicName:   "a/b",
		Payload:     []byte("x"),
	}
	sub := packets.Subscription{Filter: "a/b", Qos: 1, Identifier: 7}
	out, err := s.publishToClient(cl, sub, pk)
	require.ErrorIs(t, err, packets.CodeDisconnect)
	require.Equal(t, []int{7}, out.Properties.SubscriptionIdentifier)
}

// #216: Will Properties must be copied from CONNECT and emitted on the Will.
func TestWillPropertiesPreserved(t *testing.T) {
	cl, _, _ := newTestClient()
	pk := packets.Packet{
		ProtocolVersion: 5,
		Connect: packets.ConnectParams{
			Clean:       true,
			WillFlag:    true,
			WillTopic:   "will/topic",
			WillPayload: []byte("gone"),
			WillQos:     1,
			WillProperties: packets.Properties{
				PayloadFormat:         1,
				PayloadFormatFlag:     true,
				MessageExpiryInterval: 10,
				ContentType:           "application/json",
				ResponseTopic:         "reply/t",
				CorrelationData:       []byte("c1"),
				User:                  []packets.UserProperty{{Key: "k", Val: "v"}},
			},
		},
	}
	cl.ParseConnect("tcp", pk)
	// CorrelationData must be copied so later reuse of the input buffer cannot
	// alter the Will.
	pk.Connect.WillProperties.CorrelationData[0] = 'X'
	require.Equal(t, "application/json", cl.Properties.Will.ContentType)
	require.Equal(t, "reply/t", cl.Properties.Will.ResponseTopic)
	require.Equal(t, []byte("c1"), cl.Properties.Will.CorrelationData)
	require.Equal(t, byte(1), cl.Properties.Will.PayloadFormat)
	require.True(t, cl.Properties.Will.PayloadFormatFlag)
	require.Equal(t, uint32(10), cl.Properties.Will.MessageExpiryInterval)
	require.Equal(t, pk.Connect.WillProperties.User, cl.Properties.Will.User)
	require.Equal(t, uint32(1), cl.Properties.Will.Flag)

	s := newServer()
	hook := new(capturingWillHook)
	require.NoError(t, s.AddHook(hook, nil))
	cl.Net.Conn = nil
	s.sendLWT(cl)
	sent := hook.packets()
	require.Len(t, sent, 1)
	require.Equal(t, "application/json", sent[0].Properties.ContentType)
	require.Equal(t, "reply/t", sent[0].Properties.ResponseTopic)
	require.Equal(t, []byte("c1"), sent[0].Properties.CorrelationData)
	require.Equal(t, byte(1), sent[0].Properties.PayloadFormat)
	require.True(t, sent[0].Properties.PayloadFormatFlag)
	require.Equal(t, uint32(10), sent[0].Properties.MessageExpiryInterval)
	require.Equal(t, pk.Connect.WillProperties.User, sent[0].Properties.User)
}

// #217: a QoS 1 PUBLISH with properties must return a valid PUBACK reason code.
func TestQos1PubackReasonCodeSuccessWithProperties(t *testing.T) {
	s := newServer()
	cl, r, w := newTestClient()
	cl.Properties.ProtocolVersion = 5
	s.Clients.Add(cl)

	pk := *packets.TPacketData[packets.Publish].Get(packets.TPublishQos1Mqtt5).Packet
	pk.PacketID = 1
	pk.Properties.User = []packets.UserProperty{{Key: "k", Val: "v"}}

	go func() {
		require.NoError(t, s.processPacket(cl, pk))
		_ = w.Close()
	}()
	buf, err := io.ReadAll(r)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(buf), 5)
	require.Equal(t, byte(packets.Puback<<4), buf[0])
	require.Equal(t, pk.PacketID, binary.BigEndian.Uint16(buf[2:4]))
	require.Equal(t, packets.CodeSuccess.Code, buf[4])
	ack := packets.Packet{FixedHeader: packets.FixedHeader{Type: packets.Puback}, ReasonCode: buf[4]}
	require.True(t, ack.ReasonCodeValid())
}

// #215 end-to-end retained path: the PUBLISH returned on SUBSCRIBE must carry
// the Subscription Identifier decoded from the raw subscription.
func TestPublishRetainedToClientWithSubscriptionIdentifier(t *testing.T) {
	s := newServer()
	cl, r, w := newTestClient()
	cl.Properties.ProtocolVersion = 5
	s.Clients.Add(cl)

	sub := packets.Subscription{Filter: "a/b/c", Identifier: 7}
	subbed, count := s.Topics.Subscribe(cl.ID, sub)
	require.True(t, subbed)
	require.Equal(t, 1, count)

	retained := s.Topics.RetainMessage(*packets.TPacketData[packets.Publish].Get(packets.TPublishRetainMqtt5).Packet)
	require.Equal(t, int64(1), retained)

	go func() {
		s.publishRetainedToClient(cl, sub, false)
		time.Sleep(time.Millisecond)
		_ = w.Close()
	}()

	buf, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NotEmpty(t, buf)

	fh := packets.FixedHeader{}
	require.NoError(t, fh.Decode(buf[0]))
	remaining, headerBytes, err := packets.DecodeLength(bytes.NewReader(buf[1:]))
	require.NoError(t, err)
	fh.Remaining = remaining
	out := packets.Packet{ProtocolVersion: 5, FixedHeader: fh}
	require.NoError(t, out.PublishDecode(buf[1+headerBytes:]))
	require.Equal(t, []int{7}, out.Properties.SubscriptionIdentifier)
}

// #216 end-to-end: retained Will properties survive immediate and delayed
// delivery, including the clone of binary Correlation Data.
func TestSendLWTPropertiesRetained(t *testing.T) {
	for _, tt := range []struct {
		name  string
		delay uint32
	}{
		{name: "immediate"},
		{name: "delayed", delay: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newServer()
			defer s.stopTickers()
			cl, conn, _ := newTestClient()
			defer conn.Close()
			defer cl.Stop(nil)

			props := packets.Properties{
				ContentType:       "application/json",
				ResponseTopic:     "reply/will",
				CorrelationData:   []byte{0x00, 0xff, 0x7f},
				User:              []packets.UserProperty{{Key: "key", Val: "value"}},
				WillDelayInterval: tt.delay,
			}
			cl.ParseConnect("tcp1", packets.Packet{
				ProtocolVersion: 5,
				Connect: packets.ConnectParams{
					ClientIdentifier: "will-sender",
					WillFlag:         true,
					WillRetain:       true,
					WillTopic:        "will/properties",
					WillPayload:      []byte("{}"),
					WillProperties:   props,
				},
			})
			s.Clients.Add(cl)

			props.CorrelationData[0] = 0xff
			s.sendLWT(cl)
			if tt.delay > 0 {
				pending, ok := s.loop.willDelayed.Get(cl.ID)
				require.True(t, ok)
				require.Empty(t, s.Topics.Messages("will/properties"))
				s.sendDelayedLWT(pending.Expiry + 1)
			}

			retained := s.Topics.Messages("will/properties")
			require.Len(t, retained, 1)
			require.Equal(t, []byte("{}"), retained[0].Payload)
			require.Equal(t, props.ContentType, retained[0].Properties.ContentType)
			require.Equal(t, props.ResponseTopic, retained[0].Properties.ResponseTopic)
			require.Equal(t, []byte{0x00, 0xff, 0x7f}, retained[0].Properties.CorrelationData)
			require.Equal(t, props.User, retained[0].Properties.User)
		})
	}
}
