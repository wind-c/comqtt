package etcd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/cluster/message"
	"github.com/wind-c/comqtt/v2/cluster/utils"
	"github.com/wind-c/comqtt/v2/config"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

// TestNodeLeaveCleansUpSubscriptions verifies that a NodeLeave entry removes
// the departed node from every filter it held and drops filters that ended
// up with no nodes.
func TestNodeLeaveCleansUpSubscriptions(t *testing.T) {
	port, err := utils.GetFreePort()
	require.NoError(t, err)
	notifyCh := make(chan *message.Message, 16)
	conf := &config.Cluster{
		NodeName:      "1",
		BindAddr:      "127.0.0.1",
		RaftImpl:      config.RaftImplEtcd,
		RaftPort:      port,
		RaftDir:       t.TempDir(),
		RaftBootstrap: true,
	}
	peer, err := Setup(conf, notifyCh)
	require.NoError(t, err)
	t.Cleanup(peer.Stop)

	propose := func(tp byte, node, filter string) {
		t.Helper()
		require.NoError(t, peer.Propose(&message.Message{
			Type:    tp,
			NodeID:  node,
			Payload: []byte(filter),
		}))
	}

	propose(packets.Subscribe, "2", "a/b")
	propose(packets.Subscribe, "2", "a/c")
	propose(packets.Subscribe, "1", "a/b")

	require.Eventually(t, func() bool {
		return len(peer.Lookup("a/b")) == 2 && len(peer.Lookup("a/c")) == 1
	}, 5*time.Second, 50*time.Millisecond)

	propose(message.NodeLeave, "1", "2")

	require.Eventually(t, func() bool {
		return len(peer.Lookup("a/c")) == 0 && len(peer.Lookup("a/b")) == 1
	}, 5*time.Second, 50*time.Millisecond)
	require.Equal(t, []string{"1"}, peer.Lookup("a/b"))

	// the mirror listener is told to forget "a/c" only; "a/b" still has a
	// live registration
	var got []string
	require.Eventually(t, func() bool {
		for {
			select {
			case n := <-notifyCh:
				if n.Type != packets.Unsubscribe {
					continue
				}
				require.Equal(t, "2", n.NodeID)
				got = append(got, string(n.Payload))
				continue
			default:
			}
			return len(got) == 1
		}
	}, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, []string{"a/c"}, got)
}
