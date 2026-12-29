// SPDX-License-Identifier: MIT

package cluster

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/cluster/discovery"
	"github.com/wind-c/comqtt/v2/cluster/message"
	"github.com/wind-c/comqtt/v2/config"
)

// Only Members is needed by the relay handler.
type departureMembership struct {
	discovery.Node
	members []discovery.Member
}

func (m *departureMembership) Members() []discovery.Member { return m.members }

// A forwarded departure is accepted only by the leader and only for a node
// absent from its discovery view. Repeated departure entries remain safe.
type departureRelayPeer struct {
	stubPeer
	leader bool
	left   []string
}

func (p *departureRelayPeer) IsApplyRight() bool { return p.leader }
func (p *departureRelayPeer) Leave(node string) error {
	p.left = append(p.left, node)
	return nil
}

func TestNodeLeaveRelay(t *testing.T) {
	peer := &departureRelayPeer{leader: true}
	a := &Agent{
		Config:     &config.Cluster{NodeName: "node1"},
		raftPeer:   peer,
		membership: &departureMembership{members: []discovery.Member{{Name: "node2"}}},
	}
	relay := func(node string) {
		a.processRelayMsg(&message.Message{Type: message.NodeLeave, NodeID: "node3", Payload: []byte(node)})
	}
	relay("")
	relay("node1")
	relay("node2")
	peer.leader = false
	relay("node4")
	require.Empty(t, peer.left)
	peer.leader = true
	relay("node4")
	relay("node4")
	require.Equal(t, []string{"node4", "node4"}, peer.left)
}
