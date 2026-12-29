// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package mqtt

import (
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

type failWriteConn struct {
	net.Conn
	err error
}

func (c *failWriteConn) Write([]byte) (int, error) {
	return 0, c.err
}

func encodeConnect5(clientID string, cleanStart bool, sessionExpiry uint32) []byte {
	props := []byte{0x11, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(props[1:], sessionExpiry)
	flags := byte(0)
	if cleanStart {
		flags = 0x02
	}
	body := []byte{0, 4, 'M', 'Q', 'T', 'T', 5, flags, 0, 60, byte(len(props))}
	body = append(body, props...)
	body = append(body, byte(len(clientID)>>8), byte(len(clientID)))
	body = append(body, clientID...)
	header := []byte{packets.Connect << 4, byte(len(body))}
	return append(header, body...)
}

// #244: a connection that breaks before CONNACK must not discard an existing
// persistent session.
func TestFailedConnackKeepsPersistentSession(t *testing.T) {
	t.Run("persistent session survives", func(t *testing.T) {
		s := newServer()
		existing, _, _ := newTestClient()
		existing.ID = "persist"
		existing.Net.Conn = nil
		existing.Properties.ProtocolVersion = 5
		existing.Properties.Clean = false
		existing.Properties.Props.SessionExpiryInterval = 3600
		existing.Properties.Props.SessionExpiryIntervalFlag = true
		sub := packets.Subscription{Filter: "a/b", Qos: 1}
		existing.State.Subscriptions.Add(sub.Filter, sub)
		isNew, _ := s.Topics.Subscribe(existing.ID, sub)
		require.True(t, isNew)
		s.Clients.Add(existing)
		defer existing.Stop(nil)

		serverConn, clientConn := net.Pipe()
		defer clientConn.Close()
		failing := &failWriteConn{Conn: serverConn, err: errors.New("connack write failed")}
		go func() {
			_, _ = clientConn.Write(encodeConnect5("persist", false, 3600))
		}()

		cl := s.NewClient(failing, "tcp", "", false)
		err := s.attachClient(cl, "tcp")
		require.Error(t, err)

		stored, ok := s.Clients.Get("persist")
		require.True(t, ok, "persistent session must remain registered after failed CONNACK")
		require.Same(t, cl, stored)
		require.Equal(t, 1, stored.State.Subscriptions.Len())
		require.NotZero(t, stored.State.disconnected)

		resumed, _, _ := newTestClient()
		defer resumed.Stop(nil)
		resumed.Net.Conn = nil
		resumed.ID = "persist"
		resumed.Properties.ProtocolVersion = 5
		resumed.Properties.Props.SessionExpiryInterval = 3600
		resumed.Properties.Props.SessionExpiryIntervalFlag = true
		present := s.inheritClientSession(packets.Packet{
			Connect: packets.ConnectParams{ClientIdentifier: "persist"},
		}, resumed)
		require.True(t, present)
		require.Equal(t, 1, resumed.State.Subscriptions.Len())
	})

	t.Run("ephemeral session is removed", func(t *testing.T) {
		s := newServer()
		serverConn, clientConn := net.Pipe()
		defer clientConn.Close()
		failing := &failWriteConn{Conn: serverConn, err: errors.New("connack write failed")}
		go func() {
			_, _ = clientConn.Write(encodeConnect5("ephemeral", true, 0))
		}()

		cl := s.NewClient(failing, "tcp", "", false)
		err := s.attachClient(cl, "tcp")
		require.Error(t, err)

		_, ok := s.Clients.Get("ephemeral")
		require.False(t, ok, "expiring session must be removed after failed CONNACK")
	})

	t.Run("expiring reconnect cleans inherited session", func(t *testing.T) {
		s := newServer()
		existing, _, _ := newTestClient()
		existing.ID = "inherit-ephemeral"
		existing.Net.Conn = nil
		existing.Properties.ProtocolVersion = 5
		existing.Properties.Clean = false
		existing.Properties.Props.SessionExpiryInterval = 3600
		existing.Properties.Props.SessionExpiryIntervalFlag = true
		sub := packets.Subscription{Filter: "a/b", Qos: 1}
		existing.State.Subscriptions.Add(sub.Filter, sub)
		isNew, _ := s.Topics.Subscribe(existing.ID, sub)
		require.True(t, isNew)
		s.Clients.Add(existing)
		defer existing.Stop(nil)

		serverConn, clientConn := net.Pipe()
		defer clientConn.Close()
		failing := &failWriteConn{Conn: serverConn, err: errors.New("connack write failed")}
		go func() {
			// Clean Start=0 with Session Expiry Interval=0 inherits the
			// existing state but ends it when this connection closes.
			_, _ = clientConn.Write(encodeConnect5("inherit-ephemeral", false, 0))
		}()

		cl := s.NewClient(failing, "tcp", "", false)
		err := s.attachClient(cl, "tcp")
		require.Error(t, err)

		_, ok := s.Clients.Get("inherit-ephemeral")
		require.False(t, ok, "expired inherited session must be removed after failed CONNACK")
		require.Empty(t, s.Topics.Subscribers("a/b").Subscriptions, "inherited subscriptions must be cleaned up")
		require.Zero(t, cl.State.Inflight.Len())
	})
}

// #245: a publish racing a session takeover must not be skipped in the gap
// between removing the old client and adding the replacement.
func TestPublishSerializedWithSessionTakeover(t *testing.T) {
	s := newServer()
	existing, _, _ := newTestClient()
	defer existing.Stop(nil)
	existing.ID = "subscriber"
	existing.Net.Conn = nil
	existing.Properties.ProtocolVersion = 5

	sub := packets.Subscription{Filter: "home", Qos: 1}
	isNew, _ := s.Topics.Subscribe(existing.ID, sub)
	require.True(t, isNew)
	existing.State.Subscriptions.Add(sub.Filter, sub)
	s.Clients.Add(existing)

	unlock := s.establishMu.lock(existing.ID)
	// Mirror the critical section in attachClient/inheritClientSession:
	// old client removed from the registry before the replacement is added.
	s.Clients.Delete(existing.ID)

	replacement, _, _ := newTestClient()
	defer replacement.Stop(nil)
	replacement.ID = existing.ID
	replacement.Net.Conn = nil
	replacement.Properties.ProtocolVersion = 5

	published := make(chan struct{})
	go func() {
		s.publishToSubscribers(packets.Packet{
			FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 1},
			PacketID:    1,
			TopicName:   "home",
			Payload:     []byte("during-takeover"),
		})
		close(published)
	}()

	select {
	case <-published:
		t.Fatal("publish completed during the session takeover gap")
	case <-time.After(100 * time.Millisecond):
	}

	replacement.State.Subscriptions.Add(sub.Filter, sub)
	s.Clients.Add(replacement)
	unlock()

	select {
	case <-published:
	case <-time.After(2 * time.Second):
		t.Fatal("publish did not resume after replacement client was added")
	}
	require.Equal(t, 1, replacement.State.Inflight.Len(), "publish during takeover must be queued for the replacement client")
}
