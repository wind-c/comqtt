// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package mlist

import (
	"sync"

	"github.com/hashicorp/memberlist"
	"github.com/wind-c/comqtt/v2/cluster/discovery"
	"github.com/wind-c/comqtt/v2/cluster/log"
)

//type Event struct {
//	Type int
//	Node *memberlist.Node
//}

type NodeEvents struct {
	ech   chan *discovery.Event
	mu    sync.RWMutex
	nodes map[string]*memberlist.Node
}

func NewEvents() *NodeEvents {
	return &NodeEvents{ech: make(chan *discovery.Event, 64), nodes: make(map[string]*memberlist.Node)}
}

// Memberlist's Members() returns pointers to mutable internal nodes after
// releasing its lock. Copy a node while inside its event callback instead,
// so routing and departure reconciliation never read concurrently updated fields.
func copyNode(node *memberlist.Node) *memberlist.Node {
	snapshot := *node
	snapshot.Addr = append([]byte(nil), node.Addr...)
	snapshot.Meta = append([]byte(nil), node.Meta...)
	return &snapshot
}

func (n *NodeEvents) remember(node *memberlist.Node) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.nodes[node.Name] = copyNode(node)
}

func (n *NodeEvents) members() []*memberlist.Node {
	n.mu.RLock()
	defer n.mu.RUnlock()
	members := make([]*memberlist.Node, 0, len(n.nodes))
	for _, node := range n.nodes {
		members = append(members, copyNode(node))
	}
	return members
}

func genEvent(tp int, node *memberlist.Node) *discovery.Event {
	return &discovery.Event{
		Type: tp,
		Member: discovery.Member{
			Name: node.Name,
			Addr: node.Addr.String(),
			Port: int(node.Port),
		},
	}
}

func (n *NodeEvents) NotifyJoin(node *memberlist.Node) {
	n.remember(node)
	n.ech <- genEvent(discovery.EventJoin, node)
	onLog(node, "member join")
}

func (n *NodeEvents) NotifyLeave(node *memberlist.Node) {
	n.mu.Lock()
	delete(n.nodes, node.Name)
	n.mu.Unlock()
	n.ech <- genEvent(discovery.EventLeave, node)
	onLog(node, "member leave")
}

func (n *NodeEvents) NotifyUpdate(node *memberlist.Node) {
	n.remember(node)
	n.ech <- genEvent(discovery.EventUpdate, node)
	onLog(node, "member update")
}

func onLog(node *memberlist.Node, prompt string) {
	log.Info(prompt, "node", node.Name, "addr", node.Addr.String())
}
