// SPDX-License-Identifier: MIT

package hashicorp

import (
	"testing"

	"github.com/hashicorp/raft"
	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/cluster/message"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

func TestNodeLeaveCleansUpSubscriptions(t *testing.T) {
	notifyCh := make(chan *message.Message, 16)
	fsm := NewFsm(notifyCh)
	apply := func(tp byte, node, filter string) {
		msg := message.Message{Type: tp, NodeID: node, Payload: []byte(filter)}
		fsm.Apply(&raft.Log{Data: msg.MsgpackBytes()})
	}
	apply(packets.Subscribe, "2", "a/b")
	apply(packets.Subscribe, "2", "a/c")
	apply(packets.Subscribe, "1", "a/b")
	apply(message.NodeLeave, "1", "2")
	apply(message.NodeLeave, "1", "2")

	require.Equal(t, []string{"1"}, fsm.Lookup("a/b"))
	require.Empty(t, fsm.Lookup("a/c"))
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
