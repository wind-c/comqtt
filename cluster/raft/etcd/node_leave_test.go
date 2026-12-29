// SPDX-License-Identifier: MIT

package etcd

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/cluster/message"
	base "github.com/wind-c/comqtt/v2/cluster/raft"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

func TestNodeLeaveCleansUpSubscriptions(t *testing.T) {
	notifyCh := make(chan *message.Message, 16)
	commits := make(chan *commit)
	errors := make(chan error)
	store := &KVStore{KV: base.NewKV(), commitC: commits, errorC: errors, notifyCh: notifyCh}
	go store.readCommits()
	t.Cleanup(func() { close(commits); close(errors) })

	apply := func(tp byte, node, filter string) {
		t.Helper()
		msg := message.Message{Type: tp, NodeID: node, Payload: []byte(filter)}
		done := make(chan struct{})
		commits <- &commit{data: [][]byte{msg.MsgpackBytes()}, applyDoneC: done}
		<-done
	}
	apply(packets.Subscribe, "2", "a/b")
	apply(packets.Subscribe, "2", "a/c")
	apply(packets.Subscribe, "1", "a/b")
	apply(message.NodeLeave, "1", "2")
	apply(message.NodeLeave, "1", "2")

	require.Equal(t, []string{"1"}, store.Lookup("a/b"))
	require.Empty(t, store.Lookup("a/c"))
	var got []string
	for len(notifyCh) > 0 {
		n := <-notifyCh
		if n.Type == packets.Unsubscribe {
			require.Equal(t, "2", n.NodeID)
			got = append(got, string(n.Payload))
		}
	}
	require.Equal(t, []string{"a/c"}, got)
}
