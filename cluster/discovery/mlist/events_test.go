// SPDX-License-Identifier: MIT

package mlist

import (
	"net"
	"testing"

	"github.com/hashicorp/memberlist"
	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/cluster/log"
)

func TestNodeEventsMemberSnapshot(t *testing.T) {
	log.Init(log.DefaultOptions())
	events := NewEvents()
	node := &memberlist.Node{Name: "one", Addr: net.IP{127, 0, 0, 1}, Port: 1000, Meta: []byte("old")}
	events.NotifyJoin(node)
	node.Addr[3] = 2
	node.Meta[0] = 'X'
	node.Port = 2000
	first := events.members()
	require.Len(t, first, 1)
	require.Equal(t, net.IP{127, 0, 0, 1}, first[0].Addr)
	require.Equal(t, []byte("old"), first[0].Meta)
	require.Equal(t, uint16(1000), first[0].Port)
	events.NotifyUpdate(node)
	next := events.members()
	require.Equal(t, net.IP{127, 0, 0, 2}, next[0].Addr)
	require.Equal(t, uint16(2000), next[0].Port)
	next[0].Addr[3] = 9
	require.Equal(t, net.IP{127, 0, 0, 2}, events.members()[0].Addr)
	events.NotifyLeave(node)
	require.Empty(t, events.members())
	events.NotifyJoin(node)
	require.Len(t, events.members(), 1)
}
