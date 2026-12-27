// SPDX-License-Identifier: MIT

package cluster

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/cluster/discovery/mlist"
	"github.com/wind-c/comqtt/v2/cluster/log"
	"github.com/wind-c/comqtt/v2/cluster/message"
	"github.com/wind-c/comqtt/v2/cluster/raft"
	"github.com/wind-c/comqtt/v2/cluster/utils"
	"github.com/wind-c/comqtt/v2/config"
	"github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/hooks/auth"
	"github.com/wind-c/comqtt/v2/mqtt/listeners"
)

type departureBroker struct {
	a       *Agent
	s       *mqtt.Server
	addr    string
	stopped bool
}

func (p *departureBroker) stop() {
	if p.stopped {
		return
	}
	p.stopped = true
	p.a.Stop()
	p.s.Close()
}
func departurePort(t *testing.T) int {
	for i := 0; i < 20; i++ {
		v, e := utils.GetFreePort()
		require.NoError(t, e)
		if v > 54000 {
			continue
		}
		l, e := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", mlist.GetRaftPortFromBindPort(v)))
		if e != nil {
			continue
		}
		l.Close()
		return v
	}
	t.Fatal("no port pair")
	return 0
}
func departureStartBroker(t *testing.T, id string, impl uint, seeds []string) *departureBroker {
	bind := departurePort(t)
	mqttPort, e := utils.GetFreePort()
	require.NoError(t, e)
	conf := &config.Cluster{NodeName: id, BindAddr: "127.0.0.1", BindPort: bind, RaftImpl: impl, RaftBootstrap: len(seeds) == 0, RaftDir: t.TempDir(), GrpcEnable: false, Members: seeds, DiscoveryWay: config.DiscoveryWayMemberlist, NodesFileDir: t.TempDir(), InboundPoolSize: 32, OutboundPoolSize: 32}
	a := NewAgent(conf)
	s := mqtt.New(nil)
	require.NoError(t, s.AddHook(new(auth.AllowHook), nil))
	a.BindMqttServer(s)
	require.NoError(t, a.Start())
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(mqttPort))
	require.NoError(t, s.AddListener(listeners.NewTCP("test", addr, nil)))
	require.NoError(t, s.Serve())
	b := &departureBroker{a: a, s: s, addr: addr}
	t.Cleanup(b.stop)
	return b
}
func (b *departureBroker) seed() string {
	return net.JoinHostPort(b.a.Config.BindAddr, strconv.Itoa(b.a.Config.BindPort))
}
func departureMQTTLeader(t *testing.T, bs []*departureBroker, expected string) *departureBroker {
	t.Helper()
	var l *departureBroker
	require.Eventually(t, func() bool {
		l = nil
		for _, b := range bs {
			if b.a.raftPeer.IsApplyRight() {
				if l != nil {
					return false
				}
				l = b
			}
		}
		if l == nil {
			return false
		}
		id := l.a.Leader()
		if expected != "" && id != expected {
			return false
		}
		for _, b := range bs {
			if b.a.Leader() != id {
				return false
			}
		}
		return true
	}, 30*time.Second, 100*time.Millisecond)
	t.Log("leader", l.a.GetLocalName())
	return l
}
func departureMQTTLookup(t *testing.T, bs []*departureBroker, k string, want ...string) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, b := range bs {
			got := b.a.raftPeer.Lookup(k)
			if len(got) != len(want) {
				return false
			}
			for _, w := range want {
				found := false
				for _, g := range got {
					if g == w {
						found = true
					}
				}
				if !found {
					return false
				}
			}
		}
		return true
	}, 30*time.Second, 100*time.Millisecond, "registry %s wants %v", k, want)
	for _, b := range bs {
		t.Log(b.a.GetLocalName(), k, b.a.raftPeer.Lookup(k))
	}
}

type departureClient struct {
	c net.Conn
	r *bufio.Reader
}

func (c *departureClient) write(t *testing.T, h byte, b []byte) {
	t.Helper()
	require.Less(t, len(b), 128)
	_, err := c.c.Write(append([]byte{h, byte(len(b))}, b...))
	require.NoError(t, err)
}
func (c *departureClient) read(t *testing.T) (byte, []byte) {
	t.Helper()
	require.NoError(t, c.c.SetReadDeadline(time.Now().Add(10*time.Second)))
	h, e := c.r.ReadByte()
	require.NoError(t, e)
	n, e := c.r.ReadByte()
	require.NoError(t, e)
	require.Less(t, n, byte(128))
	b := make([]byte, int(n))
	_, e = io.ReadFull(c.r, b)
	require.NoError(t, e)
	return h, b
}
func departureStr(s string) []byte {
	b := make([]byte, 2)
	binary.BigEndian.PutUint16(b, uint16(len(s)))
	return append(b, []byte(s)...)
}
func departureMQTTConnect(t *testing.T, b *departureBroker, id string) *departureClient {
	t.Helper()
	c, e := net.DialTimeout("tcp", b.addr, 3*time.Second)
	require.NoError(t, e)
	p := &departureClient{c: c, r: bufio.NewReader(c)}
	t.Cleanup(func() { c.Close() })
	body := append([]byte{0, 4, 'M', 'Q', 'T', 'T', 4, 2, 0, 30}, departureStr(id)...)
	p.write(t, 0x10, body)
	h, bdy := p.read(t)
	require.Equal(t, byte(0x20), h)
	require.Equal(t, []byte{0, 0}, bdy)
	return p
}
func (c *departureClient) subscribe(t *testing.T, f string) {
	t.Helper()
	body := append([]byte{0, 1}, departureStr(f)...)
	body = append(body, 0)
	c.write(t, 0x82, body)
	h, b := c.read(t)
	require.Equal(t, byte(0x90), h)
	require.Equal(t, []byte{0, 1, 0}, b)
}
func (c *departureClient) publish(t *testing.T, topic, msg string) {
	c.write(t, 0x30, append(departureStr(topic), []byte(msg)...))
}
func (c *departureClient) expect(t *testing.T, topic, msg string) {
	t.Helper()
	h, body := c.read(t)
	require.Equal(t, byte(0x30), h)
	require.Equal(t, append(departureStr(topic), []byte(msg)...), body)
}

// TestLeaderDepartureCleanupAndReplacement uses actual memberlist discovery,
// replicated state and TCP MQTT clients. A fresh etcd replacement uses a
// never-used Raft ID; Hashicorp can re-add a previously removed ID.
func TestLeaderDepartureCleanupAndReplacement(t *testing.T) {
	for _, impl := range []uint{config.RaftImplEtcd, config.RaftImplHashicorp} {
		t.Run(fmt.Sprintf("impl%d", impl), func(t *testing.T) {
			log.Init(log.DefaultOptions())
			b1 := departureStartBroker(t, "1", impl, nil)
			departureMQTTLeader(t, []*departureBroker{b1}, "1")
			b2 := departureStartBroker(t, "2", impl, []string{b1.seed()})
			departureMQTTLeader(t, []*departureBroker{b1, b2}, "1")
			c2 := departureMQTTConnect(t, b2, "subscriber-2")
			c2.subscribe(t, "$share/g/live")
			departureMQTTLookup(t, []*departureBroker{b1, b2}, "$share/g/live", "2")

			b3 := departureStartBroker(t, "3", impl, []string{b1.seed(), b2.seed()})
			brokers := []*departureBroker{b1, b2, b3}
			departureMQTTLeader(t, brokers, "1")
			departureMQTTLookup(t, brokers, "$share/g/live", "2")
			pub := departureMQTTConnect(t, b3, "publisher-3")
			pub.publish(t, "live", "before")
			c2.expect(t, "live", "before")

			c1 := departureMQTTConnect(t, b1, "subscriber-1")
			c1.subscribe(t, "$share/g/live")
			c1.subscribe(t, "$share/solo/exclusive")
			departureMQTTLookup(t, brokers, "$share/g/live", "1", "2")
			departureMQTTLookup(t, brokers, "$share/solo/exclusive", "1")

			// Graceful discovery departure occurs during loss of the current
			// Raft leader. No explicit proposal or manual leave by the test.
			b1.stop()
			survivors := brokers[1:]
			departureMQTTLeader(t, survivors, "")
			departureMQTTLookup(t, survivors, "$share/g/live", "2")
			departureMQTTLookup(t, survivors, "$share/solo/exclusive")
			require.Eventually(t, func() bool {
				for _, b := range survivors {
					if len(b.a.subTree.Scan("exclusive", nil)) != 0 ||
						!b.a.raftPeer.(raft.DeparturePeer).DepartureComplete("1") {
						return false
					}
				}
				return true
			}, 15*time.Second, 100*time.Millisecond)
			for i := 0; i < 10; i++ {
				payload := fmt.Sprintf("after-%d", i)
				pub.publish(t, "live", payload)
				c2.expect(t, "live", payload)
			}

			id := "4"
			if impl == config.RaftImplHashicorp {
				id = "1"
			}
			replacement := departureStartBroker(t, id, impl, []string{b2.seed(), b3.seed()})
			all := append(survivors, replacement)
			leader := departureMQTTLeader(t, all, "")
			departureMQTTLookup(t, all, "$share/g/live", "2")
			cNew := departureMQTTConnect(t, replacement, "subscriber-replacement")
			cNew.subscribe(t, "$share/next/replacement")
			departureMQTTLookup(t, all, "$share/next/replacement", id)

			if id == "1" {
				// A delayed relay about the preceding broker is not a command
				// to erase the now-alive replacement's subscriptions.
				leader.a.processRelayMsg(&message.Message{
					Type: message.NodeLeave, NodeID: "3", Payload: []byte(id),
				})
				time.Sleep(1100 * time.Millisecond)
				departureMQTTLookup(t, all, "$share/next/replacement", id)
			}
			pub.publish(t, "replacement", "new-broker")
			cNew.expect(t, "replacement", "new-broker")
		})
	}
}
