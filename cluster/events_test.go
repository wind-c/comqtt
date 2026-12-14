// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package cluster

import (
	"sync"
	"testing"
	"time"

	"github.com/panjf2000/ants/v2"
	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/cluster/discovery"
	"github.com/wind-c/comqtt/v2/cluster/topics"
	"github.com/wind-c/comqtt/v2/config"
	"github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

// stubMembership records every node a message was forwarded to.
type stubMembership struct {
	mu   sync.Mutex
	sent []string
}

func (m *stubMembership) Setup() error                        { return nil }
func (m *stubMembership) Stop()                               {}
func (m *stubMembership) BindMqttServer(server *mqtt.Server)  {}
func (m *stubMembership) LocalAddr() string                   { return "" }
func (m *stubMembership) LocalName() string                   { return "node1" }
func (m *stubMembership) Members() []discovery.Member         { return nil }
func (m *stubMembership) EventChan() <-chan *discovery.Event  { return nil }
func (m *stubMembership) SendToOthers(msg []byte)             {}
func (m *stubMembership) Stat() map[string]int64              { return nil }
func (m *stubMembership) Join(existing []string) (int, error) { return 0, nil }
func (m *stubMembership) Leave() error                        { return nil }
func (m *stubMembership) SendToNode(nodeName string, msg []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, nodeName)
	return nil
}

func (m *stubMembership) sentTo() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.sent))
	copy(out, m.sent)
	return out
}

// A will has already been routed through publishToSubscribers by the time
// OnWillSent runs, and that first pass forwards it to the cluster with the
// shared-filter outcomes attached. OnWillSent must not submit the packet
// again: a shared group whose local member received the will would get a
// second copy from a remote holder.
func TestOnWillSentDoesNotResubmitWill(t *testing.T) {
	peer := &stubPeer{nodes: map[string][]string{
		"$share/g1/a/b":      {"node1", "node2"},
		"$SYS/broker/uptime": {"node2"},
	}}
	membership := &stubMembership{}
	subTree := topics.New()
	subTree.Subscribe("$share/g1/a/b")
	subTree.Subscribe("$SYS/broker/uptime")
	pool, err := ants.NewPool(8)
	require.NoError(t, err)
	defer pool.Release()

	a := &Agent{
		Config:     &config.Cluster{NodeName: "node1"},
		raftPeer:   peer,
		membership: membership,
		subTree:    subTree,
		OutPool:    pool,
	}
	hook := &MqttEventHook{agent: a}
	cl := &mqtt.Client{ID: "client1"}

	// normal topic: publishToSubscribers already forwarded the will, the
	// hook stays out of it
	hook.OnWillSent(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish},
		TopicName:   "a/b",
		Payload:     []byte("gone"),
	})
	time.Sleep(300 * time.Millisecond)
	require.Empty(t, membership.sentTo(), "will was submitted to the cluster a second time")

	// $SYS topics never reach the cluster through the publish path, so the
	// hook still forwards them
	hook.OnWillSent(cl, packets.Packet{
		FixedHeader: packets.FixedHeader{Type: packets.Publish},
		TopicName:   "$SYS/broker/uptime",
		Payload:     []byte("1"),
	})
	require.Eventually(t, func() bool {
		return len(membership.sentTo()) == 1
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"node2"}, membership.sentTo())
}
