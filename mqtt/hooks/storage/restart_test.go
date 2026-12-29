// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package storage_test

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	rv8 "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/hooks/auth"
	"github.com/wind-c/comqtt/v2/mqtt/hooks/storage/badger"
	"github.com/wind-c/comqtt/v2/mqtt/hooks/storage/bolt"
	"github.com/wind-c/comqtt/v2/mqtt/hooks/storage/redis"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

// testClient is the client side of a connection with a persistent session.
type testClient struct {
	t       *testing.T
	version byte
	conn    net.Conn
	r       *bufio.Reader
	done    chan error
}

func connect(t *testing.T, s *mqtt.Server, id string, version byte) *testClient {
	conn, remote := net.Pipe()
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	c := &testClient{t: t, version: version, conn: conn, r: bufio.NewReader(conn), done: make(chan error, 1)}
	go func() { c.done <- s.EstablishConnection("test", remote) }()
	c.send(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Connect},
		Connect:     packets.ConnectParams{ProtocolName: []byte("MQTT"), ClientIdentifier: id, Keepalive: 30},
		Properties:  packets.Properties{SessionExpiryInterval: 300, SessionExpiryIntervalFlag: true, ReceiveMaximum: 1},
	})
	require.Contains(t, c.next(), "Connack")
	return c
}

func (c *testClient) send(pk packets.Packet) {
	pk.ProtocolVersion = c.version
	encode := map[byte]func(*bytes.Buffer) error{
		packets.Connect:   pk.ConnectEncode,
		packets.Subscribe: pk.SubscribeEncode,
		packets.Publish:   pk.PublishEncode,
		packets.Puback:    pk.PubackEncode,
		packets.Pubrec:    pk.PubrecEncode,
		packets.Pubrel:    pk.PubrelEncode,
		packets.Pubcomp:   pk.PubcompEncode,
	}
	buf := new(bytes.Buffer)
	require.NoError(c.t, encode[pk.FixedHeader.Type](buf))
	_, err := c.conn.Write(buf.Bytes())
	require.NoError(c.t, err)
}

// next describes the next packet from the broker, or why there is none.
func (c *testClient) next() string {
	b, err := c.r.ReadByte()
	if err != nil {
		return "no packet: " + err.Error()
	}
	pk := packets.Packet{ProtocolVersion: c.version}
	require.NoError(c.t, pk.FixedHeader.Decode(b))
	n, _, err := packets.DecodeLength(c.r)
	require.NoError(c.t, err)
	body := make([]byte, n)
	_, err = io.ReadFull(c.r, body)
	require.NoError(c.t, err)

	name := packets.PacketNames[pk.FixedHeader.Type]
	switch pk.FixedHeader.Type {
	case packets.Publish:
		require.NoError(c.t, pk.PublishDecode(body))
		return fmt.Sprintf("%s %d %s dup=%v", name, pk.PacketID, pk.Payload, pk.FixedHeader.Dup)
	case packets.Pingresp:
		return name
	default:
		return fmt.Sprintf("%s %d", name, uint16(body[0])<<8|uint16(body[1]))
	}
}

func (c *testClient) ack(kind byte, id uint16) {
	c.send(packets.Packet{FixedHeader: packets.FixedHeader{Type: kind}, PacketID: id})
}

func (c *testClient) subscribe(filter string, qos byte) {
	c.send(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Subscribe, Qos: 1},
		PacketID:    9,
		Filters:     packets.Subscriptions{{Filter: filter, Qos: qos}},
	})
	require.Equal(c.t, "Suback 9", c.next())
}

// publish sends a QoS 2 message and completes its handshake.
func (c *testClient) publish(topic, payload string) {
	c.send(packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish, Qos: 2},
		PacketID:    1,
		TopicName:   topic,
		Payload:     []byte(payload),
	})
	require.Equal(c.t, "Pubrec 1", c.next())
	c.send(packets.Packet{FixedHeader: packets.FixedHeader{Type: packets.Pubrel, Qos: 1}, PacketID: 1})
	require.Equal(c.t, "Pubcomp 1", c.next())
}

// resent lists what the broker sends to a returning client before it answers a ping.
func (c *testClient) resent() []string {
	go func() { _, _ = c.conn.Write([]byte{packets.Pingreq << 4, 0}) }()
	got := []string{}
	for {
		pk := c.next()
		if pk == "Pingresp" {
			return got
		}
		got = append(got, pk)
		if strings.HasPrefix(pk, "no packet") {
			return got
		}
	}
}

// close drops the connection and waits for the broker to finish with it.
func (c *testClient) close() {
	_ = c.conn.Close()
	<-c.done
}

// Messages in flight to a client must survive a restart of the broker and go to
// that client, not to the one which published them.
func TestInflightSurvivesRestart(t *testing.T) {
	for _, store := range []string{"bolt", "badger", "redis"} {
		t.Run(store, func(t *testing.T) {
			dir, mr := t.TempDir(), miniredis.RunT(t)
			start := func() *mqtt.Server {
				s := mqtt.New(&mqtt.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
				require.NoError(t, s.AddHook(new(auth.AllowHook), nil))
				switch store {
				case "bolt":
					require.NoError(t, s.AddHook(new(bolt.Hook), &bolt.Options{Path: filepath.Join(dir, "bolt.db")}))
				case "badger":
					require.NoError(t, s.AddHook(new(badger.Hook), &badger.Options{Path: dir}))
				case "redis":
					require.NoError(t, s.AddHook(new(redis.Hook), &redis.Options{Options: &rv8.Options{Addr: mr.Addr()}}))
				}
				require.NoError(t, s.Serve())
				return s
			}

			s := start()
			sub5 := connect(t, s, "sub5", 5) // allows one message in flight
			sub5.subscribe("jobs", 1)
			sub5.close()
			sub3 := connect(t, s, "sub3", 4)
			sub3.subscribe("jobs", 2)
			sub3.close()
			online := connect(t, s, "online", 5)
			online.subscribe("other", 1)

			pub := connect(t, s, "pub", 4)
			pub.publish("jobs", "a")
			pub.publish("other", "c")
			pub.publish("other", "d")
			pub.close()

			// This client gets a message before the restart, only the PUBACK is missing.
			require.Equal(t, "Publish 1 c dup=false", online.next())
			online.close()

			// The second message is queued after a restart, before its clients are back.
			require.NoError(t, s.Close())
			s = start()
			pub = connect(t, s, "pub", 4)
			pub.publish("jobs", "b")
			pub.close()

			require.NoError(t, s.Close())
			s = start()

			sub5 = connect(t, s, "sub5", 5)
			require.Equal(t, []string{"Publish 1 a dup=false"}, sub5.resent())
			sub5.ack(packets.Puback, 1)
			require.Equal(t, "Publish 2 b dup=false", sub5.next())
			sub5.ack(packets.Puback, 2)
			sub5.close()

			sub3 = connect(t, s, "sub3", 4)
			require.Equal(t, []string{"Publish 1 a dup=false", "Publish 2 b dup=false"}, sub3.resent())
			for id := uint16(1); id <= 2; id++ {
				sub3.ack(packets.Pubrec, id)
				require.Equal(t, fmt.Sprintf("Pubrel %d", id), sub3.next())
				sub3.ack(packets.Pubcomp, id)
			}
			sub3.close()

			online = connect(t, s, "online", 5)
			require.Equal(t, []string{"Publish 1 c dup=true"}, online.resent())
			online.ack(packets.Puback, 1)
			require.Equal(t, "Publish 2 d dup=true", online.next()) // may have been sent too
			online.ack(packets.Puback, 2)
			online.close()

			pub = connect(t, s, "pub", 4)
			require.Empty(t, pub.resent())
			pub.close()

			// Everything is acknowledged, so nothing may come back.
			require.NoError(t, s.Close())
			s = start()
			for id, version := range map[string]byte{"sub5": 5, "sub3": 4, "online": 5, "pub": 4} {
				c := connect(t, s, id, version)
				require.Empty(t, c.resent(), id)
				c.close()
			}
			require.NoError(t, s.Close())
		})
	}
}
