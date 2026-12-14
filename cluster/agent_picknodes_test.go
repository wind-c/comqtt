// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package cluster

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/cluster/message"
	"github.com/wind-c/comqtt/v2/config"
)

type stubPeer struct {
	nodes map[string][]string
}

func (p *stubPeer) Join(nodeID, addr string) error     { return nil }
func (p *stubPeer) Leave(nodeID string) error          { return nil }
func (p *stubPeer) Propose(msg *message.Message) error { return nil }
func (p *stubPeer) Lookup(key string) []string         { return p.nodes[key] }
func (p *stubPeer) IsApplyRight() bool                 { return true }
func (p *stubPeer) GetLeader() (addr, id string)       { return "", "" }
func (p *stubPeer) GenPeersFile(file string) error     { return nil }
func (p *stubPeer) Stop()                              {}

func TestPickNodesSharedSkipsLocalAfterFailedDelivery(t *testing.T) {
	peer := &stubPeer{nodes: map[string][]string{
		"$share/g1/a/b": {"node1", "node2"},
		"a/b":           {"node1", "node2"},
	}}
	a := &Agent{Config: &config.Cluster{NodeName: "node1"}, raftPeer: peer}

	// local delivery of the shared filter failed (e.g. the selected
	// member's write queue was full): the message has to reach another
	// member of the group, not be suppressed as if it was sent
	ns := a.pickNodes("$share/g1/a/b", map[string]bool{"$share/g1/a/b": false})
	require.Equal(t, []string{"node2"}, ns)

	// a successful local delivery still suppresses the forward
	ns = a.pickNodes("$share/g1/a/b", map[string]bool{"$share/g1/a/b": true})
	require.Empty(t, ns)

	// no local delivery attempt recorded: forward to the remote holder
	ns = a.pickNodes("$share/g1/a/b", nil)
	require.Equal(t, []string{"node2"}, ns)

	// the local node is the only holder and its delivery failed: nothing
	// to forward to, and the lookup must not loop back to ourselves
	peer2 := &stubPeer{nodes: map[string][]string{"$share/g2/a/b": {"node1"}}}
	a2 := &Agent{Config: &config.Cluster{NodeName: "node1"}, raftPeer: peer2}
	ns = a2.pickNodes("$share/g2/a/b", map[string]bool{"$share/g2/a/b": false})
	require.Empty(t, ns)

	// non-shared filters still reach every holder, including the local one
	ns = a.pickNodes("a/b", nil)
	require.ElementsMatch(t, []string{"node1", "node2"}, ns)
}

func TestPickNodesSharedNeverPicksLocal(t *testing.T) {
	peer := &stubPeer{nodes: map[string][]string{
		"$share/g3/a/b": {"node1", "node2", "node3"},
	}}
	a := &Agent{Config: &config.Cluster{NodeName: "node1"}, raftPeer: peer}

	// the random pick runs over the remote candidates only, no matter how
	// often the local node appears in the lookup result
	for i := 0; i < 100; i++ {
		ns := a.pickNodes("$share/g3/a/b", map[string]bool{"$share/g3/a/b": false})
		require.Len(t, ns, 1)
		require.NotEqual(t, "node1", ns[0])
	}
}
