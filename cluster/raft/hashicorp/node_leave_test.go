package hashicorp

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/cluster/message"
	"github.com/wind-c/comqtt/v2/cluster/utils"
	"github.com/wind-c/comqtt/v2/config"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

// createPeerWithNotify builds a single-node raft peer whose mirror
// notifications can be collected by the test.
func createPeerWithNotify(t *testing.T, notifyCh chan *message.Message) *Peer {
	port, err := utils.GetFreePort()
	require.NoError(t, err)
	conf := &config.Cluster{
		NodeName:      "node1",
		BindAddr:      "127.0.0.1",
		RaftImpl:      config.RaftImplHashicorp,
		RaftPort:      port,
		RaftDir:       t.TempDir(),
		RaftBootstrap: true,
	}
	peer, err := Setup(conf, notifyCh)
	require.NoError(t, err)
	t.Cleanup(peer.Stop)
	return peer
}

// TestNodeLeaveCleansUpSubscriptions verifies that a NodeLeave entry removes
// the departed node from every filter it held, drops filters that ended up
// with no nodes, and notifies the mirror only about those dropped filters.
func TestNodeLeaveCleansUpSubscriptions(t *testing.T) {
	notifyCh := make(chan *message.Message, 16)
	peer := createPeerWithNotify(t, notifyCh)

	propose := func(tp byte, node, filter string) {
		t.Helper()
		require.NoError(t, peer.Propose(&message.Message{
			Type:    tp,
			NodeID:  node,
			Payload: []byte(filter),
		}))
	}

	propose(packets.Subscribe, "node2", "a/b")
	propose(packets.Subscribe, "node2", "a/c")
	propose(packets.Subscribe, "node1", "a/b")

	require.Eventually(t, func() bool {
		return len(peer.Lookup("a/b")) == 2 && len(peer.Lookup("a/c")) == 1
	}, 5*time.Second, 50*time.Millisecond)

	// node2 goes away; its registrations must vanish and "a/c" (which only
	// node2 held) must disappear entirely.
	propose(message.NodeLeave, "node1", "node2")

	require.Eventually(t, func() bool {
		return len(peer.Lookup("a/c")) == 0 && len(peer.Lookup("a/b")) == 1
	}, 5*time.Second, 50*time.Millisecond)
	require.Equal(t, []string{"node1"}, peer.Lookup("a/b"))

	// exactly one mirror notification: unsubscribe "a/c". "a/b" still has
	// node1, so its mirror entry must survive.
	var got []string
	require.Eventually(t, func() bool {
		for {
			select {
			case n := <-notifyCh:
				if n.Type != packets.Unsubscribe {
					continue
				}
				require.Equal(t, "node2", n.NodeID)
				got = append(got, string(n.Payload))
				continue
			default:
			}
			return len(got) == 1
		}
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, []string{"a/c"}, got)
}
