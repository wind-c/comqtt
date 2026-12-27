package cluster

import (
	"testing"
	"time"

	"github.com/panjf2000/ants/v2"
	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/cluster/discovery"
	"github.com/wind-c/comqtt/v2/cluster/message"
	"github.com/wind-c/comqtt/v2/cluster/raft/hashicorp"
	"github.com/wind-c/comqtt/v2/cluster/utils"
	"github.com/wind-c/comqtt/v2/config"
	"github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

// eventMembership is a discovery.Node stub whose EventChan is driven by the
// test, so node departures can be injected without a real serf cluster.
type eventMembership struct {
	ech chan *discovery.Event
}

func (m *eventMembership) Setup() error                        { return nil }
func (m *eventMembership) Stop()                               {}
func (m *eventMembership) BindMqttServer(*mqtt.Server)         {}
func (m *eventMembership) LocalAddr() string                   { return "127.0.0.1" }
func (m *eventMembership) LocalName() string                   { return "node1" }
func (m *eventMembership) Members() []discovery.Member         { return nil }
func (m *eventMembership) EventChan() <-chan *discovery.Event  { return m.ech }
func (m *eventMembership) SendToOthers(msg []byte)             {}
func (m *eventMembership) Stat() map[string]int64              { return nil }
func (m *eventMembership) Join(existing []string) (int, error) { return 0, nil }
func (m *eventMembership) Leave() error                        { return nil }
func (m *eventMembership) SendToNode(name string, msg []byte) error {
	return nil
}

// TestNodeLeavePurgesStoreAndMirror runs the whole departure pipeline for
// one node: a remote subscription lands in the raft store and the local
// mirror, and a leave event for that node removes it from both.
func TestNodeLeavePurgesStoreAndMirror(t *testing.T) {
	raftPort, err := utils.GetFreePort()
	require.NoError(t, err)

	conf := &config.Cluster{
		NodeName:      "node1",
		BindAddr:      "127.0.0.1",
		RaftImpl:      config.RaftImplHashicorp,
		RaftPort:      raftPort,
		RaftDir:       t.TempDir(),
		RaftBootstrap: true,
		GrpcEnable:    false,
		NodesFileDir:  t.TempDir(),
	}
	a := NewAgent(conf)

	peer, err := hashicorp.Setup(conf, a.raftNotifyCh)
	require.NoError(t, err)
	a.raftPeer = peer

	pool, err := ants.NewPool(4)
	require.NoError(t, err)
	a.raftPool = pool

	membership := &eventMembership{ech: make(chan *discovery.Event, 4)}
	a.membership = membership

	t.Cleanup(func() {
		a.cancel()
		pool.Release()
		peer.Stop()
	})

	go a.raftApplyListener()
	go a.processNodeEvent()

	// a remote node subscribes; both the store and the local mirror must
	// learn about it
	a.raftPropose(&message.Message{
		Type:    packets.Subscribe,
		NodeID:  "node2",
		Payload: []byte("a/b"),
	})
	require.Eventually(t, func() bool {
		return len(a.raftPeer.Lookup("a/b")) == 1
	}, 5*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		return len(a.subTree.Scan("a/b", make([]string, 0))) == 1
	}, 5*time.Second, 50*time.Millisecond)

	// node2 leaves the cluster
	membership.ech <- &discovery.Event{
		Type: discovery.EventLeave,
		Member: discovery.Member{
			Name: "node2",
			Addr: "127.0.0.1",
			Tags: map[string]string{discovery.TagRaftPort: "9999"},
		},
	}

	require.Eventually(t, func() bool {
		return len(a.raftPeer.Lookup("a/b")) == 0
	}, 5*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		return len(a.subTree.Scan("a/b", make([]string, 0))) == 0
	}, 5*time.Second, 50*time.Millisecond)
}
