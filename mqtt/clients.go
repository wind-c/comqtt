// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2023 mochi-mqtt, mochi-co
// SPDX-FileContributor: mochi-co, wind

package mqtt

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/xid"

	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

const (
	defaultKeepalive             uint16 = 10 // the default connection keepalive value in seconds
	defaultClientProtocolVersion byte   = 4  // the default mqtt protocol version of connecting clients (if somehow unspecified).

	// maxPacketPreallocBytes is the largest body allocated up front from the
	// declared Remaining Length. Larger bodies are read incrementally.
	maxPacketPreallocBytes = 1024 * 64
)

// Client session inheritance way
const (
	InheritWayNew = iota
	InheritWayLocal
	InheritWayRemote
)

// ReadFn is the function signature for the function used for reading and processing new packets.
type ReadFn func(*Client, packets.Packet) error

// Clients contains a map of the clients known by the broker.
type Clients struct {
	internal map[string]*Client // clients known by the broker, keyed on client id.
	sync.RWMutex
}

// NewClients returns an instance of Clients.
func NewClients() *Clients {
	return &Clients{
		internal: make(map[string]*Client),
	}
}

// Add adds a new client to the clients map, keyed on client id.
func (cl *Clients) Add(val *Client) {
	cl.Lock()
	defer cl.Unlock()
	cl.internal[val.ID] = val
}

// GetAll returns all the clients.
func (cl *Clients) GetAll() map[string]*Client {
	cl.RLock()
	defer cl.RUnlock()
	m := map[string]*Client{}
	for k, v := range cl.internal {
		m[k] = v
	}
	return m
}

// Get returns the value of a client if it exists.
func (cl *Clients) Get(id string) (*Client, bool) {
	cl.RLock()
	defer cl.RUnlock()
	val, ok := cl.internal[id]
	return val, ok
}

// Len returns the length of the clients map.
func (cl *Clients) Len() int {
	cl.RLock()
	defer cl.RUnlock()
	val := len(cl.internal)
	return val
}

// Delete removes a client from the internal map.
func (cl *Clients) Delete(id string) {
	cl.Lock()
	defer cl.Unlock()
	delete(cl.internal, id)
}

// CompareAndDelete removes a client only if the map still holds that exact
// client, so a stale cleanup cannot drop a newer connection with the same id.
func (cl *Clients) CompareAndDelete(id string, val *Client) bool {
	cl.Lock()
	defer cl.Unlock()
	if cur, ok := cl.internal[id]; ok && cur == val {
		delete(cl.internal, id)
		return true
	}
	return false
}

// GetByListener returns clients matching a listener id.
func (cl *Clients) GetByListener(id string) []*Client {
	cl.RLock()
	defer cl.RUnlock()
	clients := make([]*Client, 0, len(cl.internal))
	for _, client := range cl.internal {
		if client.Net.Listener == id && !client.Closed() {
			clients = append(clients, client)
		}
	}
	return clients
}

// Client contains information about a client known by the broker.
type Client struct {
	Properties   ClientProperties       // client properties
	State        ClientState            // the operational state of the client.
	Net          ClientConnection       // network connection state of the client
	ID           string                 // the client id.
	ops          *ops                   // ops provides a reference to server ops.
	sync.RWMutex                        // mutex
	InheritWay   int                    // session inheritance way
	Ext          map[string]interface{} // client extension.
	ConnectedAt  time.Time              // time the client connected
	bytesRecv    atomic.Int64           // total bytes received by this client
	bytesSent    atomic.Int64           // total bytes sent by this client
}

func (cl *Client) BytesRecv() int64 { return cl.bytesRecv.Load() }
func (cl *Client) BytesSent() int64 { return cl.bytesSent.Load() }

// ClientConnection contains the connection transport and metadata for the client.
type ClientConnection struct {
	Conn     net.Conn          // the net.Conn used to establish the connection
	bconn    *bufio.ReadWriter // a buffered net.Conn for reading packets
	Remote   string            // the remote address of the client
	Listener string            // listener id of the client
	Inline   bool              // if true, the client is the built-in 'inline' embedded client
}

// ClientProperties contains the properties which define the client behaviour.
type ClientProperties struct {
	Props           packets.Properties
	Will            Will
	Username        []byte
	ProtocolVersion byte
	Clean           bool
}

// Will contains the last will and testament details for a client connection.
type Will struct {
	Payload               []byte                 // -
	User                  []packets.UserProperty // -
	TopicName             string                 // -
	Flag                  uint32                 // 0,1
	WillDelayInterval     uint32                 // -
	Qos                   byte                   // -
	Retain                bool                   // -
	PayloadFormat         byte                   `json:"payloadFormat,omitempty"`
	PayloadFormatFlag     bool                   `json:"payloadFormatFlag,omitempty"`
	MessageExpiryInterval uint32                 `json:"messageExpiryInterval,omitempty"`
	ContentType           string                 `json:"contentType,omitempty"`
	ResponseTopic         string                 `json:"responseTopic,omitempty"`
	CorrelationData       []byte                 `json:"correlationData,omitempty"`
}

// ClientState tracks the state of the client.
type ClientState struct {
	TopicAliases    TopicAliases         // a map of topic aliases
	stopCause       atomic.Value         // reason for stopping
	Inflight        *Inflight            // a map of in-flight qos messages
	Subscriptions   *Subscriptions       // a map of the subscription filters a client maintains
	disconnected    int64                // the time the client disconnected in unix time, for calculating expiry
	outbound        chan *packets.Packet // queue for pending outbound packets
	endOnce         sync.Once            // only end once
	isTakenOver     uint32               // used to identify orphaned clients
	packetID        uint32               // the current highest packetID
	open            context.Context      // indicate that the client is open for packet exchange
	cancelOpen      context.CancelFunc   // cancel function for open context
	outboundQty     int32                // number of messages currently in the outbound queue
	Keepalive       uint16               // the number of seconds the connection can wait
	ServerKeepalive bool                 // keepalive was set by the server
}

// newClient returns a new instance of Client. This is almost exclusively used by Server
// for creating new clients, but it lives here because it's not dependent.
func newClient(c net.Conn, o *ops) *Client {
	ctx, cancel := context.WithCancel(context.Background())
	cl := &Client{
		State: ClientState{
			Inflight:      NewInflights(),
			Subscriptions: NewSubscriptions(),
			TopicAliases:  NewTopicAliases(o.options.Capabilities.TopicAliasMaximum),
			open:          ctx,
			cancelOpen:    cancel,
			Keepalive:     defaultKeepalive,
			outbound:      make(chan *packets.Packet, o.options.Capabilities.MaximumClientWritesPending),
		},
		Properties: ClientProperties{
			ProtocolVersion: defaultClientProtocolVersion, // default protocol version
		},
		ops:         o,
		Ext:         make(map[string]interface{}),
		ConnectedAt: time.Now(),
	}

	if c != nil {
		cl.Net = ClientConnection{
			Conn: c,
			bconn: bufio.NewReadWriter(
				bufio.NewReaderSize(c, o.options.ClientNetReadBufferSize),
				bufio.NewWriterSize(c, o.options.ClientNetWriteBufferSize),
			),
			Remote: c.RemoteAddr().String(),
		}
	}

	return cl
}

// WriteLoop ranges over pending outbound messages and writes them to the client connection.
func (cl *Client) WriteLoop() {
	for {
		select {
		case pk, ok := <-cl.State.outbound:
			if !ok {
				// channel is closed, exit
				return
			}

			written, dropped, err := cl.writePacket(*pk)
			if err != nil {
				cl.ops.log.Error("failed publishing packet", "error", err, "client", cl.ID, "packet", pk)
				if errors.Is(err, packets.ErrPacketTooLarge) {
					// [MQTT-3.1.2-25] discard packets that exceed the client's
					// Maximum Packet Size and complete their flow locally.
					cl.discardOversizedPacket(*pk, true)
				} else if errors.Is(err, net.ErrWriteToConnected) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) {
					// If it's a network error, stop the client
					cl.Stop(err)
					return
				}
			} else if dropped {
				cl.discardExpiredPublish(*pk, true)
			} else if written && pk.FixedHeader.Type == packets.Publish {
				cl.State.Inflight.MarkPublishSent(pk.PacketID)
			}
			atomic.AddInt32(&cl.State.outboundQty, -1)
		case <-cl.State.open.Done():
			return
		}
	}
}

// ParseConnect parses the connect parameters and properties for a client.
func (cl *Client) ParseConnect(lid string, pk packets.Packet) {
	cl.Net.Listener = lid

	cl.Properties.ProtocolVersion = pk.ProtocolVersion
	cl.Properties.Username = pk.Connect.Username
	cl.Properties.Clean = pk.Connect.Clean
	cl.Properties.Props = pk.Properties.Copy(false)

	cl.State.Keepalive = pk.Connect.Keepalive                                              // [MQTT-3.2.2-22]
	cl.State.Inflight.ResetReceiveQuota(int32(cl.ops.options.Capabilities.ReceiveMaximum)) // server receive max per client
	cl.State.Inflight.ResetSendQuota(int32(cl.Properties.Props.ReceiveMaximum))            // client receive max
	cl.State.TopicAliases.Outbound = NewOutboundTopicAliases(cl.Properties.Props.TopicAliasMaximum)

	cl.ID = pk.Connect.ClientIdentifier
	if cl.ID == "" {
		cl.ID = xid.New().String() // [MQTT-3.1.3-6] [MQTT-3.1.3-7]
		cl.Properties.Props.AssignedClientID = cl.ID
	}

	if pk.Connect.WillFlag {
		cl.Properties.Will = Will{
			Qos:                   pk.Connect.WillQos,
			Retain:                pk.Connect.WillRetain,
			Payload:               pk.Connect.WillPayload,
			TopicName:             pk.Connect.WillTopic,
			WillDelayInterval:     pk.Connect.WillProperties.WillDelayInterval,
			User:                  pk.Connect.WillProperties.User,
			PayloadFormat:         pk.Connect.WillProperties.PayloadFormat,
			PayloadFormatFlag:     pk.Connect.WillProperties.PayloadFormatFlag,
			MessageExpiryInterval: pk.Connect.WillProperties.MessageExpiryInterval,
			ContentType:           pk.Connect.WillProperties.ContentType,
			ResponseTopic:         pk.Connect.WillProperties.ResponseTopic,
			CorrelationData:       bytes.Clone(pk.Connect.WillProperties.CorrelationData),
		}
		if pk.Properties.SessionExpiryIntervalFlag &&
			pk.Properties.SessionExpiryInterval < pk.Connect.WillProperties.WillDelayInterval {
			cl.Properties.Will.WillDelayInterval = pk.Properties.SessionExpiryInterval
		}
		if pk.Connect.WillFlag {
			cl.Properties.Will.Flag = 1 // atomic for checking
		}
	}
}

// refreshDeadline refreshes the read/write deadline for the net.Conn connection.
func (cl *Client) refreshDeadline(keepalive uint16) {
	var expiry time.Time // nil time can be used to disable deadline if keepalive = 0
	if keepalive > 0 {
		expiry = time.Now().Add(time.Duration(keepalive+(keepalive/2)) * time.Second) // [MQTT-3.1.2-22]
	}

	if cl.Net.Conn != nil {
		_ = cl.Net.Conn.SetDeadline(expiry) // [MQTT-3.1.2-22]
	}
}

// NextPacketID returns the next available (unused) packet id for the client.
// If no unused packet ids are available, an error is returned and the client
// should be disconnected.
func (cl *Client) NextPacketID() (i uint32, err error) {
	cl.Lock()
	defer cl.Unlock()

	i = cl.State.packetID
	started := i
	overflowed := false
	for {
		if overflowed && i == started {
			return 0, packets.ErrQuotaExceeded
		}

		if i >= cl.ops.options.Capabilities.maximumPacketID {
			overflowed = true
			i = 0
			continue
		}

		i++

		if _, ok := cl.State.Inflight.getOutbound(uint16(i)); !ok {
			cl.State.packetID = i
			return i, nil
		}
	}
}

// ResendInflightMessages attempts to resend any pending inflight messages to connected clients.
func (cl *Client) ResendInflightMessages(force bool) error {
	if cl.State.Inflight.Len() == 0 {
		return nil
	}

	for _, tk := range cl.State.Inflight.GetAll(false) {
		tk.Mods.Inbound = isInboundAck(tk)
		if tk.FixedHeader.Type == packets.Publish {
			// [MQTT-3.3.1-1] DUP=1 only for packets transmitted before.
			tk.FixedHeader.Dup = !cl.State.Inflight.IsUnsent(tk.PacketID)
			if atomic.LoadInt32(&cl.State.Inflight.maximumSendQuota) > 0 &&
				atomic.LoadInt32(&cl.State.Inflight.sendQuota) <= 0 {
				// No receive quota available: leave the packet queued so the
				// normal drain path sends it once an acknowledgement frees a slot.
				if tk.Expiry >= 0 {
					tk.Expiry = -1
					cl.State.Inflight.Set(tk)
				}
				cl.ops.hooks.OnQosPublish(cl, tk, tk.Created, 0)
				continue
			}
		}

		cl.ops.hooks.OnQosPublish(cl, tk, tk.Created, 0)
		written, dropped, err := cl.writePacket(tk)
		if err != nil {
			if errors.Is(err, packets.ErrPacketTooLarge) {
				// [MQTT-3.1.2-25] discard the oversized packet and continue
				// with the remaining queue instead of aborting the connection.
				cl.discardOversizedPacket(tk, false)
				continue
			}
			return err
		}
		if dropped {
			cl.discardExpiredPublish(tk, false)
			continue
		}

		if written && tk.FixedHeader.Type == packets.Publish {
			cl.State.Inflight.MarkPublishSent(tk.PacketID) // [MQTT-3.3.1-1] [MQTT-3.3.1-3]
			cl.State.Inflight.DecreaseSendQuota()
		}

		if tk.FixedHeader.Type == packets.Puback || tk.FixedHeader.Type == packets.Pubcomp {
			if ok := cl.State.Inflight.deletePacket(tk); ok {
				cl.ops.hooks.OnQosComplete(cl, tk)
				atomic.AddInt64(&cl.ops.info.Inflight, -1)
			}
		}
	}

	return nil
}

// discardOversizedPacket removes an in-flight packet that exceeds the client's
// Maximum Packet Size. [MQTT-3.1.2-25] requires the server to discard it
// without sending it and behave as if it had completed sending that message.
func (cl *Client) discardOversizedPacket(m packets.Packet, restoreSendQuota bool) {
	var (
		tk packets.Packet
		ok bool
	)
	if isInboundAck(m) {
		tk, ok = cl.State.Inflight.getInbound(m.PacketID)
	} else {
		tk, ok = cl.State.Inflight.getOutbound(m.PacketID)
	}
	if !ok || !cl.State.Inflight.deletePacket(tk) {
		return
	}
	tk.Mods.Inbound = isInboundAck(tk)
	cl.ops.hooks.OnQosDropped(cl, tk)
	atomic.AddInt64(&cl.ops.info.Inflight, -1)
	if restoreSendQuota && tk.FixedHeader.Type == packets.Publish {
		cl.State.Inflight.IncreaseSendQuota()
	}
}

// discardExpiredPublish removes an expired outbound PUBLISH that was never
// written to the connection and restores quota only when the caller had
// already consumed a send slot for it.
func (cl *Client) discardExpiredPublish(m packets.Packet, restoreSendQuota bool) {
	tk, ok := cl.State.Inflight.getOutbound(m.PacketID)
	if !ok || !cl.State.Inflight.deleteOutbound(tk.PacketID) {
		return
	}
	tk.Mods.Inbound = false
	cl.ops.hooks.OnQosDropped(cl, tk)
	atomic.AddInt64(&cl.ops.info.Inflight, -1)
	if restoreSendQuota && tk.FixedHeader.Type == packets.Publish {
		cl.State.Inflight.IncreaseSendQuota()
	}
}

// ClearInflights deletes all inflight messages for the client, e.g. for a disconnected user with a clean session.
func (cl *Client) ClearInflights(now, maximumExpiry int64) []uint16 {
	deleted := []uint16{}
	for _, tk := range cl.State.Inflight.GetAll(false) {
		if (tk.Expiry > 0 && tk.Expiry < now) || tk.Created+maximumExpiry < now {
			if ok := cl.State.Inflight.deletePacket(tk); ok {
				tk.Mods.Inbound = isInboundAck(tk)
				cl.ops.hooks.OnQosDropped(cl, tk)
				atomic.AddInt64(&cl.ops.info.Inflight, -1)
				deleted = append(deleted, tk.PacketID)
			}
		}
	}

	return deleted
}

// ClearExpiredInflights deletes expired in-flight messages, except PUBLISH
// packets that have already been sent: once onward delivery has started, the
// QoS handshake must be allowed to complete rather than being dropped by
// message expiry ([MQTT-3.3.2-5]).
func (cl *Client) ClearExpiredInflights(now, maximumExpiry int64) []uint16 {
	deleted := []uint16{}
	for _, tk := range cl.State.Inflight.GetAll(false) {
		if tk.FixedHeader.Type == packets.Publish && !cl.State.Inflight.IsUnsent(tk.PacketID) {
			continue
		}
		if (tk.Expiry > 0 && tk.Expiry < now) || tk.Created+maximumExpiry < now {
			if ok := cl.State.Inflight.deletePacket(tk); ok {
				tk.Mods.Inbound = isInboundAck(tk)
				cl.ops.hooks.OnQosDropped(cl, tk)
				atomic.AddInt64(&cl.ops.info.Inflight, -1)
				cl.State.Inflight.ReleaseQuota(tk) // [MQTT-3.1.2-22] expiry ends the flow
				deleted = append(deleted, tk.PacketID)
			}
		}
	}

	return deleted
}

// Read reads incoming packets from the connected client and transforms them into
// packets to be handled by the packetHandler.
func (cl *Client) Read(packetHandler ReadFn) error {
	var err error

	for {
		if cl.Closed() {
			return nil
		}

		cl.refreshDeadline(cl.State.Keepalive)
		fh := new(packets.FixedHeader)
		err = cl.ReadFixedHeader(fh)
		if err != nil {
			return err
		}

		pk, err := cl.ReadPacket(fh)
		if err != nil {
			return err
		}

		err = packetHandler(cl, pk) // Process inbound packet.
		if err != nil {
			return err
		}
	}
}

// Stop instructs the client to shut down all processing goroutines and disconnect.
func (cl *Client) Stop(err error) {
	cl.State.endOnce.Do(func() {

		if cl.Net.Conn != nil {
			_ = cl.Net.Conn.Close() // omit close error
		}

		if err != nil {
			cl.State.stopCause.Store(err)
		}

		if cl.State.cancelOpen != nil {
			cl.State.cancelOpen()
		}

		atomic.StoreInt64(&cl.State.disconnected, time.Now().Unix())
	})
}

// StopCause returns the reason the client connection was stopped, if any.
func (cl *Client) StopCause() error {
	if cl.State.stopCause.Load() == nil {
		return nil
	}
	return cl.State.stopCause.Load().(error)
}

// Closed returns true if client connection is closed.
func (cl *Client) Closed() bool {
	return cl.State.open == nil || cl.State.open.Err() != nil
}

// ReadFixedHeader reads in the values of the next packet's fixed header.
func (cl *Client) ReadFixedHeader(fh *packets.FixedHeader) error {
	if cl.Net.bconn == nil {
		return ErrConnectionClosed
	}

	b, err := cl.Net.bconn.ReadByte()
	if err != nil {
		return err
	}

	err = fh.Decode(b)
	if err != nil {
		return err
	}

	var bu int
	fh.Remaining, bu, err = packets.DecodeLength(cl.Net.bconn)
	if err != nil {
		return err
	}

	if cl.ops.options.Capabilities.MaximumPacketSize > 0 && uint32(fh.Remaining+1) > cl.ops.options.Capabilities.MaximumPacketSize {
		return packets.ErrPacketTooLarge // [MQTT-3.2.2-15]
	}

	atomic.AddInt64(&cl.ops.info.BytesReceived, int64(bu+1))
	cl.bytesRecv.Add(int64(bu + 1))
	return nil
}

// readRemaining reads exactly size bytes from r. A body larger than
// maxPacketPreallocBytes is grown as it arrives, so a peer cannot reserve
// memory it never sends. Errors match io.ReadFull.
func readRemaining(r io.Reader, size int) ([]byte, error) {
	if size <= maxPacketPreallocBytes {
		p := make([]byte, size)
		if _, err := io.ReadFull(r, p); err != nil {
			return nil, err
		}
		return p, nil
	}

	p := make([]byte, 0, maxPacketPreallocBytes)
	for len(p) < size {
		if len(p) == cap(p) {
			// grow geometrically, but never past the declared length
			n := cap(p) * 2
			if n > size {
				n = size
			}
			grown := make([]byte, len(p), n)
			copy(grown, p)
			p = grown
		}

		m, err := r.Read(p[len(p):cap(p)])
		p = p[:len(p)+m]
		if err != nil {
			if len(p) >= size {
				// io.ReadAtLeast clears err once the minimum is reached, so a
				// read that completes the body succeeds even with an error
				return p, nil
			}
			if err == io.EOF && len(p) > 0 {
				// the peer stopped mid-body
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
	}

	return p, nil
}

// ReadPacket reads the remaining buffer into an MQTT packet.
func (cl *Client) ReadPacket(fh *packets.FixedHeader) (pk packets.Packet, err error) {
	atomic.AddInt64(&cl.ops.info.PacketsReceived, 1)

	pk.ProtocolVersion = cl.Properties.ProtocolVersion // inherit client protocol version for decoding
	pk.FixedHeader = *fh
	p, err := readRemaining(cl.Net.bconn, pk.FixedHeader.Remaining)
	if err != nil {
		return pk, err
	}
	n := len(p)

	atomic.AddInt64(&cl.ops.info.BytesReceived, int64(n))
	cl.bytesRecv.Add(int64(n))

	// Decode the remaining packet values using a fresh copy of the bytes,
	// otherwise the next packet will change the data of this one.
	px := append([]byte{}, p[:]...)
	switch pk.FixedHeader.Type {
	case packets.Connect:
		err = pk.ConnectDecode(px)
	case packets.Disconnect:
		err = pk.DisconnectDecode(px)
	case packets.Connack:
		err = pk.ConnackDecode(px)
	case packets.Publish:
		err = pk.PublishDecode(px)
		if err == nil {
			atomic.AddInt64(&cl.ops.info.MessagesReceived, 1)
		}
	case packets.Puback:
		err = pk.PubackDecode(px)
	case packets.Pubrec:
		err = pk.PubrecDecode(px)
	case packets.Pubrel:
		err = pk.PubrelDecode(px)
	case packets.Pubcomp:
		err = pk.PubcompDecode(px)
	case packets.Subscribe:
		err = pk.SubscribeDecode(px)
	case packets.Suback:
		err = pk.SubackDecode(px)
	case packets.Unsubscribe:
		err = pk.UnsubscribeDecode(px)
	case packets.Unsuback:
		err = pk.UnsubackDecode(px)
	case packets.Pingreq:
	case packets.Pingresp:
	case packets.Auth:
		err = pk.AuthDecode(px)
	default:
		err = fmt.Errorf("invalid packet type; %v", pk.FixedHeader.Type)
	}

	if err != nil {
		return pk, err
	}

	pk, err = cl.ops.hooks.OnPacketRead(cl, pk)
	return
}

// WritePacket encodes and writes a packet to the client.
func (cl *Client) WritePacket(pk packets.Packet) error {
	_, _, err := cl.writePacket(pk)
	return err
}

func (cl *Client) writePacket(pk packets.Packet) (bool, bool, error) {
	if cl.Closed() {
		return false, false, ErrConnectionClosed
	}

	if cl.Net.Conn == nil {
		return true, false, nil
	}

	if pk.Expiry > 0 {
		remaining := pk.Expiry - time.Now().Unix()
		if remaining <= 0 {
			if pk.FixedHeader.Type == packets.Publish && pk.Properties.MessageExpiryInterval > 0 {
				return false, true, nil
			}
			pk.Properties.MessageExpiryInterval = 0
		} else {
			pk.Properties.MessageExpiryInterval = uint32(remaining) // [MQTT-3.3.2-6]
		}
	}

	pk.ProtocolVersion = cl.Properties.ProtocolVersion
	if pk.Mods.MaxSize == 0 { // NB we use this statement to embed client packet sizes in tests
		pk.Mods.MaxSize = cl.Properties.Props.MaximumPacketSize
	}

	if cl.Properties.Props.RequestProblemInfoFlag && cl.Properties.Props.RequestProblemInfo == 0x0 {
		pk.Mods.DisallowProblemInfo = true // [MQTT-3.1.2-29] strict, no problem info on any packet if set
	}

	if pk.FixedHeader.Type != packets.Connack || cl.Properties.Props.RequestResponseInfo == 0x1 || cl.ops.options.Capabilities.Compatibilities.AlwaysReturnResponseInfo {
		pk.Mods.AllowResponseInfo = true // [MQTT-3.1.2-28] we need to know which properties we can encode
	}

	pk = cl.ops.hooks.OnPacketEncode(cl, pk)

	var err error
	buf := new(bytes.Buffer)
	switch pk.FixedHeader.Type {
	case packets.Connect:
		err = pk.ConnectEncode(buf)
	case packets.Connack:
		err = pk.ConnackEncode(buf)
	case packets.Publish:
		err = pk.PublishEncode(buf)
	case packets.Puback:
		err = pk.PubackEncode(buf)
	case packets.Pubrec:
		err = pk.PubrecEncode(buf)
	case packets.Pubrel:
		err = pk.PubrelEncode(buf)
	case packets.Pubcomp:
		err = pk.PubcompEncode(buf)
	case packets.Subscribe:
		err = pk.SubscribeEncode(buf)
	case packets.Suback:
		err = pk.SubackEncode(buf)
	case packets.Unsubscribe:
		err = pk.UnsubscribeEncode(buf)
	case packets.Unsuback:
		err = pk.UnsubackEncode(buf)
	case packets.Pingreq:
		err = pk.PingreqEncode(buf)
	case packets.Pingresp:
		err = pk.PingrespEncode(buf)
	case packets.Disconnect:
		err = pk.DisconnectEncode(buf)
	case packets.Auth:
		err = pk.AuthEncode(buf)
	default:
		err = fmt.Errorf("%w: %v", packets.ErrNoValidPacketAvailable, pk.FixedHeader.Type)
	}
	if err != nil {
		return false, false, err
	}

	if pk.Mods.MaxSize > 0 && uint32(buf.Len()) > pk.Mods.MaxSize {
		return false, false, packets.ErrPacketTooLarge // [MQTT-3.1.2-24] [MQTT-3.1.2-25]
	}

	nb := net.Buffers{buf.Bytes()}
	n, err := func() (int64, error) {
		cl.Lock()
		defer cl.Unlock()
		return nb.WriteTo(cl.Net.Conn)
	}()
	if err != nil {
		return false, false, err
	}

	atomic.AddInt64(&cl.ops.info.BytesSent, n)
	cl.bytesSent.Add(n)
	atomic.AddInt64(&cl.ops.info.PacketsSent, 1)
	if pk.FixedHeader.Type == packets.Publish {
		atomic.AddInt64(&cl.ops.info.MessagesSent, 1)
	}

	cl.ops.hooks.OnPacketSent(cl, pk, buf.Bytes())

	return true, false, nil
}
