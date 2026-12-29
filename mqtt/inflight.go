// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2023 mochi-mqtt, mochi-co
// SPDX-FileContributor: mochi-co

package mqtt

import (
	"sort"
	"sync"
	"sync/atomic"

	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

// Inflight is a map of InflightMessage keyed on packet id.
type Inflight struct {
	sync.RWMutex
	sendQuotaMu         sync.Mutex                // serializes send quota updates with queue scheduling
	internal            map[uint16]packets.Packet // outbound (server->client) inflight packets
	inbound             map[uint16]packets.Packet // inbound (client->server) qos ack state
	unsent              map[uint16]struct{}       // PUBLISH packets not yet transmitted to the client
	receiveQuota        int32                     // remaining inbound qos quota for flow control
	sendQuota           int32                     // remaining outbound qos quota for flow control
	maximumReceiveQuota int32                     // maximum allowed receive quota
	maximumSendQuota    int32                     // maximum allowed send quota
}

// isInboundAck reports whether m belongs to the client->server packet
// identifier namespace as an acknowledgement state.
func isInboundAck(m packets.Packet) bool {
	switch m.FixedHeader.Type {
	case packets.Puback, packets.Pubrec, packets.Pubcomp:
		return true
	}
	return false
}

// NewInflights returns a new instance of an Inflight packets map.
func NewInflights() *Inflight {
	return &Inflight{
		internal: map[uint16]packets.Packet{},
		inbound:  map[uint16]packets.Packet{},
		unsent:   map[uint16]struct{}{},
	}
}

// Set adds or updates an inflight packet by packet id.
func (i *Inflight) Set(m packets.Packet) bool {
	i.Lock()
	defer i.Unlock()

	if isInboundAck(m) {
		_, ok := i.inbound[m.PacketID]
		i.inbound[m.PacketID] = m
		return !ok
	}

	_, ok := i.internal[m.PacketID]
	i.internal[m.PacketID] = m
	if m.FixedHeader.Type != packets.Publish {
		delete(i.unsent, m.PacketID)
	}
	return !ok
}

// Get returns an inflight packet by packet id.
func (i *Inflight) Get(id uint16) (packets.Packet, bool) {
	i.RLock()
	defer i.RUnlock()
	return i.GetNoLock(id)
}

// GetNoLock returns an inflight packet by packet id without locking.
func (i *Inflight) GetNoLock(id uint16) (packets.Packet, bool) {
	if m, ok := i.internal[id]; ok {
		return m, true
	}
	if m, ok := i.inbound[id]; ok {
		return m, true
	}
	return packets.Packet{}, false
}

func (i *Inflight) getOutbound(id uint16) (packets.Packet, bool) {
	i.RLock()
	defer i.RUnlock()
	m, ok := i.internal[id]
	return m, ok
}

func (i *Inflight) getInbound(id uint16) (packets.Packet, bool) {
	i.RLock()
	defer i.RUnlock()
	m, ok := i.inbound[id]
	return m, ok
}

// Len returns the size of the inflight messages map.
func (i *Inflight) Len() int {
	i.RLock()
	defer i.RUnlock()
	return len(i.internal) + len(i.inbound)
}

// Clone returns a new instance of Inflight with the same message data.
// This is used when transferring inflights from a taken-over session.
func (i *Inflight) Clone() *Inflight {
	c := NewInflights()
	i.RLock()
	defer i.RUnlock()
	for k, v := range i.internal {
		c.internal[k] = v
	}
	for k, v := range i.inbound {
		c.inbound[k] = v
	}
	for id := range i.unsent {
		if _, ok := c.internal[id]; ok {
			c.unsent[id] = struct{}{}
		}
	}
	return c
}

// GetAll returns all the inflight messages.
func (i *Inflight) GetAll(immediate bool) []packets.Packet {
	i.RLock()
	defer i.RUnlock()
	return i.getAllNoLock(immediate)
}

// getAllNoLock returns all the inflight messages without locking.
func (i *Inflight) getAllNoLock(immediate bool) []packets.Packet {
	m := []packets.Packet{}
	add := func(v packets.Packet) {
		if !immediate || (immediate && v.Expiry < 0) {
			m = append(m, v)
		}
	}
	for _, v := range i.internal {
		add(v)
	}
	for _, v := range i.inbound {
		add(v)
	}

	sort.Slice(m, func(a, b int) bool {
		if m[a].Created != m[b].Created {
			return m[a].Created < m[b].Created
		}
		if m[a].PacketID != m[b].PacketID {
			return m[a].PacketID < m[b].PacketID
		}
		// Created is a unixtime with one-second resolution, so messages
		// published in the same second tie and the map order above is
		// randomised. Packet ids ascend and survive resend and session
		// restore, but inbound and outbound entries can now share an id, so
		// use the packet type as a final total-order tie-breaker [MQTT-4.6.0-1].
		return m[a].FixedHeader.Type < m[b].FixedHeader.Type
	})

	return m
}

// NextImmediate returns the next inflight packet which is indicated to be sent immediately.
// This typically occurs when the quota has been exhausted, and we need to wait until new quota
// is free to continue sending.
func (i *Inflight) NextImmediate() (packets.Packet, bool) {
	i.RLock()
	defer i.RUnlock()

	m := i.getAllNoLock(true)
	if len(m) > 0 {
		return m[0], true
	}

	return packets.Packet{}, false
}

// MarkUnsent records that an in-flight PUBLISH has not been transmitted yet.
func (i *Inflight) MarkUnsent(id uint16) {
	i.Lock()
	defer i.Unlock()

	if m, ok := i.internal[id]; ok && m.FixedHeader.Type == packets.Publish {
		if i.unsent == nil {
			i.unsent = map[uint16]struct{}{}
		}
		i.unsent[id] = struct{}{}
	}
}

// IsUnsent reports whether the in-flight PUBLISH has not been transmitted yet.
func (i *Inflight) IsUnsent(id uint16) bool {
	i.RLock()
	defer i.RUnlock()

	_, ok := i.unsent[id]
	return ok
}

// MarkPublishSent records that an in-flight PUBLISH has been transmitted at
// least once and clears any pending-quota (-1) marker. The packet remains
// in-flight until its QoS handshake completes.
func (i *Inflight) MarkPublishSent(id uint16) {
	i.Lock()
	defer i.Unlock()

	m, ok := i.internal[id]
	if !ok || m.FixedHeader.Type != packets.Publish {
		return
	}
	delete(i.unsent, id)
	if m.Expiry < 0 {
		m.Expiry = 0
		i.internal[id] = m
	}
}

// Delete removes an in-flight message from the maps. Returns true if a message existed.
func (i *Inflight) Delete(id uint16) bool {
	i.Lock()
	defer i.Unlock()

	_, okOut := i.internal[id]
	_, okIn := i.inbound[id]
	delete(i.internal, id)
	delete(i.inbound, id)
	delete(i.unsent, id)

	return okOut || okIn
}

func (i *Inflight) deleteOutbound(id uint16) bool {
	i.Lock()
	defer i.Unlock()

	_, ok := i.internal[id]
	delete(i.internal, id)
	delete(i.unsent, id)
	return ok
}

func (i *Inflight) deleteInbound(id uint16) bool {
	i.Lock()
	defer i.Unlock()

	_, ok := i.inbound[id]
	delete(i.inbound, id)
	return ok
}

func (i *Inflight) deletePacket(m packets.Packet) bool {
	if isInboundAck(m) {
		return i.deleteInbound(m.PacketID)
	}
	return i.deleteOutbound(m.PacketID)
}

// TakeRecieveQuota reduces the receive quota by 1.
func (i *Inflight) DecreaseReceiveQuota() {
	for {
		q := atomic.LoadInt32(&i.receiveQuota)
		if q <= 0 || atomic.CompareAndSwapInt32(&i.receiveQuota, q, q-1) {
			return
		}
	}
}

// TakeRecieveQuota increases the receive quota by 1.
func (i *Inflight) IncreaseReceiveQuota() {
	for {
		q := atomic.LoadInt32(&i.receiveQuota)
		if q >= atomic.LoadInt32(&i.maximumReceiveQuota) || atomic.CompareAndSwapInt32(&i.receiveQuota, q, q+1) {
			return
		}
	}
}

// ResetReceiveQuota resets the receive quota to the maximum allowed value.
func (i *Inflight) ResetReceiveQuota(n int32) {
	atomic.StoreInt32(&i.receiveQuota, n)
	atomic.StoreInt32(&i.maximumReceiveQuota, n)
}

// DecreaseSendQuota reduces the send quota by 1.
func (i *Inflight) DecreaseSendQuota() {
	i.sendQuotaMu.Lock()
	defer i.sendQuotaMu.Unlock()
	for {
		q := atomic.LoadInt32(&i.sendQuota)
		if q <= 0 || atomic.CompareAndSwapInt32(&i.sendQuota, q, q-1) {
			return
		}
	}
}

// IncreaseSendQuota increases the send quota by 1.
func (i *Inflight) IncreaseSendQuota() {
	i.sendQuotaMu.Lock()
	defer i.sendQuotaMu.Unlock()
	for {
		q := atomic.LoadInt32(&i.sendQuota)
		if q >= atomic.LoadInt32(&i.maximumSendQuota) || atomic.CompareAndSwapInt32(&i.sendQuota, q, q+1) {
			return
		}
	}
}

// ResetSendQuota resets the send quota to the maximum allowed value.
func (i *Inflight) ResetSendQuota(n int32) {
	i.sendQuotaMu.Lock()
	defer i.sendQuotaMu.Unlock()
	atomic.StoreInt32(&i.sendQuota, n)
	atomic.StoreInt32(&i.maximumSendQuota, n)
}

// tryReserveSendQuota reserves one send quota slot for id or marks the packet
// as queued when no slot is available. The quota check, consumption and queue
// marker are atomic with quota increases from acknowledgements.
func (i *Inflight) tryReserveSendQuota(id uint16) bool {
	i.sendQuotaMu.Lock()
	defer i.sendQuotaMu.Unlock()
	if atomic.LoadInt32(&i.maximumSendQuota) <= 0 {
		return true
	}
	if q := atomic.LoadInt32(&i.sendQuota); q > 0 {
		atomic.StoreInt32(&i.sendQuota, q-1)
		return true
	}
	i.Lock()
	if m, ok := i.internal[id]; ok {
		m.Expiry = -1
		i.internal[id] = m
	}
	i.Unlock()
	return false
}

// nextImmediateWithQuota atomically consumes one send quota slot and returns
// the next queued packet. It does nothing when no quota or queued packet is
// available.
func (i *Inflight) nextImmediateWithQuota() (packets.Packet, bool) {
	i.sendQuotaMu.Lock()
	defer i.sendQuotaMu.Unlock()
	if atomic.LoadInt32(&i.sendQuota) <= 0 {
		return packets.Packet{}, false
	}
	m, ok := i.NextImmediate()
	if !ok {
		return packets.Packet{}, false
	}
	q := atomic.LoadInt32(&i.sendQuota)
	atomic.StoreInt32(&i.sendQuota, q-1)
	return m, true
}

// ReleaseQuota restores the flow-control slots an inflight entry holds when it
// is removed outside the normal QoS handshake: a PUBLISH holds one send slot,
// a PUBREL ack holds one send plus one receive slot, a PUBREC ack holds one
// receive slot. [MQTT-3.1.2-22]
func (i *Inflight) ReleaseQuota(m packets.Packet) {
	switch m.FixedHeader.Type {
	case packets.Publish:
		if m.Expiry >= 0 {
			i.IncreaseSendQuota()
		}
	case packets.Pubrel:
		i.IncreaseSendQuota()
		i.IncreaseReceiveQuota()
	case packets.Pubrec:
		i.IncreaseReceiveQuota()
	}
}
