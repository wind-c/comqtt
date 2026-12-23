// SPDX-License-Identifier: MIT
// SPDX-FileContributor: carlos-inilive

package cluster

import (
	"bytes"
	"encoding/gob"
	"io"
	"net"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"
	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/cluster/log"
	"github.com/wind-c/comqtt/v2/cluster/message"
	"github.com/wind-c/comqtt/v2/cluster/raft/hashicorp"
	"github.com/wind-c/comqtt/v2/cluster/utils"
	"github.com/wind-c/comqtt/v2/config"
	"github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

// The raft store reports a filter once, when its first node subscribes, and
// once more when its last node leaves, whichever nodes those are. The index
// has to follow both reports even if they are about the local node: it is the
// only thing that makes a publish look up the other nodes of the filter.
func TestSubTreeFollowsRaftStore(t *testing.T) {
	const (
		sub   = packets.Subscribe
		unsub = packets.Unsubscribe
	)
	type step struct {
		tp   byte
		node string
	}
	cases := []struct {
		name    string
		filter  string
		steps   []step
		indexed bool
	}{
		{"local node only", "sensors/1", []step{{sub, "1"}}, true},
		{"local node first, then a remote node", "sensors/1", []step{{sub, "1"}, {sub, "2"}}, true},
		{"remote node first, then the local node", "sensors/1", []step{{sub, "2"}, {sub, "1"}}, true},
		{"subscriber moves to a remote node", "sensors/1", []step{{sub, "1"}, {sub, "2"}, {unsub, "1"}}, true},
		{"subscriber moves to the local node", "sensors/1", []step{{sub, "2"}, {sub, "1"}, {unsub, "2"}}, true},
		{"remote node leaves last", "sensors/1", []step{{sub, "1"}, {sub, "2"}, {unsub, "1"}, {unsub, "2"}}, false},
		{"local node leaves last", "sensors/1", []step{{sub, "2"}, {sub, "1"}, {unsub, "2"}, {unsub, "1"}}, false},
		{"shared group, local node first", "$share/g1/sensors/1", []step{{sub, "1"}, {sub, "2"}, {unsub, "1"}}, true},
		{"shared group, local node leaves last", "$share/g1/sensors/1", []step{{sub, "2"}, {sub, "1"}, {unsub, "2"}, {unsub, "1"}}, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := NewAgent(&config.Cluster{NodeName: "1"})
			defer a.cancel()
			go a.raftApplyListener()

			fsm := hashicorp.NewFsm(a.raftNotifyCh)
			apply := func(tp byte, node, filter string) {
				msg := message.Message{Type: tp, NodeID: node, Payload: []byte(filter)}
				fsm.Apply(&hraft.Log{Data: msg.MsgpackBytes()})
			}
			for _, s := range c.steps {
				apply(s.tp, s.node, c.filter)
			}

			// the listener handles the reports in order, so once this one is
			// indexed the steps above have been handled too
			apply(sub, "2", "done")
			require.Eventually(t, func() bool {
				return len(a.subTree.Scan("done", nil)) == 1
			}, 5*time.Second, time.Millisecond)

			if c.indexed {
				require.Equal(t, []string{c.filter}, a.subTree.Scan("sensors/1", nil))
			} else {
				require.Empty(t, a.subTree.Scan("sensors/1", nil))
			}
		})
	}
}

// A node that comes back from a snapshot gets its own filters replayed. It has
// to index them, because a remote node that subscribes later is not reported.
func TestSubTreeFollowsRaftStoreAfterRestore(t *testing.T) {
	a := NewAgent(&config.Cluster{NodeName: "1"})
	defer a.cancel()
	go a.raftApplyListener()

	var snapshot bytes.Buffer
	require.NoError(t, gob.NewEncoder(&snapshot).Encode(map[string][]string{"sensors/1": {"1"}}))
	fsm := hashicorp.NewFsm(a.raftNotifyCh)
	require.NoError(t, fsm.Restore(io.NopCloser(&snapshot)))

	msg := message.Message{Type: packets.Subscribe, NodeID: "2", Payload: []byte("sensors/1")}
	fsm.Apply(&hraft.Log{Data: msg.MsgpackBytes()})
	require.Equal(t, []string{"1", "2"}, fsm.Lookup("sensors/1"))
	require.Eventually(t, func() bool {
		return len(a.subTree.Scan("sensors/1", nil)) == 1
	}, 5*time.Second, time.Millisecond)
}

// startTwoNodes starts nodes "1" and "2" as one cluster. The names are numbers
// because the etcd peer requires it.
func startTwoNodes(t *testing.T, raftImpl uint) (*Agent, *Agent) {
	t.Helper()
	log.Init(log.DefaultOptions())

	ports := make([]int, 4)
	for i := range ports {
		port, err := utils.GetFreePort()
		require.NoError(t, err)
		ports[i] = port
	}
	members := []string{
		net.JoinHostPort("127.0.0.1", strconv.Itoa(ports[0])),
		net.JoinHostPort("127.0.0.1", strconv.Itoa(ports[1])),
	}

	agents := make([]*Agent, 2)
	t.Cleanup(func() {
		// cancel both nodes first, so that none of them proposes the leave of
		// the other one while it is shutting down itself
		for _, a := range agents {
			if a != nil {
				a.cancel()
			}
		}
		for _, a := range agents {
			if a != nil && a.membership != nil {
				a.Stop()
			}
		}
	})
	for i := range agents {
		agents[i] = NewAgent(&config.Cluster{
			NodeName:      strconv.Itoa(i + 1),
			RaftImpl:      raftImpl,
			BindAddr:      "127.0.0.1",
			BindPort:      ports[i],
			RaftPort:      ports[i+2],
			RaftBootstrap: i == 0,
			RaftDir:       filepath.Join(t.TempDir(), "raft"),
			Members:       members,
			DiscoveryWay:  config.DiscoveryWaySerf,
			NodesFileDir:  t.TempDir(),
		})
		agents[i].BindMqttServer(mqtt.New(&mqtt.Options{InlineClient: true}))
		require.NoError(t, agents[i].Start())

		// node 1 only adds a node that joins while it is the leader
		require.Eventually(t, func() bool {
			return agents[0].Leader() == "1"
		}, 20*time.Second, 50*time.Millisecond, "node 1 did not become the leader")
	}

	require.Eventually(t, func() bool {
		return agents[1].Leader() == "1"
	}, 20*time.Second, 50*time.Millisecond, "node 2 did not join the cluster")
	return agents[0], agents[1]
}

func TestPublishReachesSubscribersOnOtherNodes(t *testing.T) {
	for name, raftImpl := range map[string]uint{
		"hashicorp": config.RaftImplHashicorp,
		"etcd":      config.RaftImplEtcd,
	} {
		t.Run(name, func(t *testing.T) {
			node1, node2 := startTwoNodes(t, raftImpl)

			received := make(chan string, 1024)
			subscribe := func(t *testing.T, a *Agent, filter string) {
				t.Helper()
				name := a.GetLocalName()
				require.NoError(t, a.mqttServer.Subscribe(filter, 1, func(_ *mqtt.Client, _ packets.Subscription, pk packets.Packet) {
					received <- name + " " + pk.TopicName
				}))
			}
			unsubscribe := func(t *testing.T, a *Agent, filter string) {
				t.Helper()
				require.NoError(t, a.mqttServer.Unsubscribe(filter, 1))
			}
			// waitForNodes waits until both nodes have applied the change.
			waitForNodes := func(t *testing.T, filter string, nodes ...string) {
				t.Helper()
				for _, a := range []*Agent{node1, node2} {
					require.Eventually(t, func() bool {
						got := a.raftPeer.Lookup(filter)
						if len(got) != len(nodes) {
							return false
						}
						for _, n := range nodes {
							if !utils.Contains(got, n) {
								return false
							}
						}
						return true
					}, 10*time.Second, 10*time.Millisecond, "node %s did not apply %s on nodes %v", a.GetLocalName(), filter, nodes)
				}
			}
			// requireDelivery publishes on one node until the subscriber on
			// the other one gets the message.
			requireDelivery := func(t *testing.T, from *Agent, topic, to string) {
				t.Helper()
				require.Eventually(t, func() bool {
					require.NoError(t, from.mqttServer.Publish(topic, []byte("21.5"), false, 0))
					timeout := time.After(100 * time.Millisecond)
					for {
						select {
						case got := <-received:
							if got == to+" "+topic {
								return true
							}
						case <-timeout:
							return false
						}
					}
				}, 5*time.Second, 10*time.Millisecond, "publish on node %s did not reach the subscriber on node %s", from.GetLocalName(), to)
			}

			t.Run("second subscriber is on another node", func(t *testing.T) {
				subscribe(t, node1, "sensors/1")
				waitForNodes(t, "sensors/1", "1")
				subscribe(t, node2, "sensors/1")
				waitForNodes(t, "sensors/1", "1", "2")

				requireDelivery(t, node1, "sensors/1", "2")
				requireDelivery(t, node2, "sensors/1", "1")
			})

			t.Run("subscriber moves to another node", func(t *testing.T) {
				subscribe(t, node1, "sensors/2")
				waitForNodes(t, "sensors/2", "1")
				// the new node subscribes before the old one has noticed that
				// the client is gone
				subscribe(t, node2, "sensors/2")
				waitForNodes(t, "sensors/2", "1", "2")
				unsubscribe(t, node1, "sensors/2")
				waitForNodes(t, "sensors/2", "2")

				requireDelivery(t, node1, "sensors/2", "2")
			})

			t.Run("last subscriber leaves", func(t *testing.T) {
				subscribe(t, node2, "sensors/3")
				waitForNodes(t, "sensors/3", "2")
				subscribe(t, node1, "sensors/3")
				waitForNodes(t, "sensors/3", "1", "2")
				unsubscribe(t, node2, "sensors/3")
				waitForNodes(t, "sensors/3", "1")
				unsubscribe(t, node1, "sensors/3")
				waitForNodes(t, "sensors/3")

				for _, a := range []*Agent{node1, node2} {
					require.Eventually(t, func() bool {
						return len(a.subTree.Scan("sensors/3", nil)) == 0
					}, 5*time.Second, 10*time.Millisecond, "node %s still indexes the filter", a.GetLocalName())
				}
			})
		})
	}
}
