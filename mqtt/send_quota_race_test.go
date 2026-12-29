// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package mqtt

import (
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

type freeingQuotaHook struct {
	HookBase
}

func (h *freeingQuotaHook) ID() string { return "freeing-quota" }
func (h *freeingQuotaHook) Provides(b byte) bool {
	return b == OnQosPublish
}
func (h *freeingQuotaHook) OnQosPublish(cl *Client, pk packets.Packet, sent int64, resends int) {
	// Simulate a PUBACK freeing the only send slot while the publish hook is
	// running (the publisher and subscriber run on different goroutines).
	cl.State.Inflight.IncreaseSendQuota()
}

// #247: a quota increment arriving between the quota check and reservation
// must not be lost, leaving a packet queued even though the slot is free.
func TestPublishToClientDoesNotLoseQuotaFreedDuringHook(t *testing.T) {
	s := newServer()
	require.NoError(t, s.AddHook(new(freeingQuotaHook), nil))

	cl, _, _ := newTestClient()
	cl.Net.Conn = nil // inspect state without writing to the wire
	cl.Properties.ProtocolVersion = 5
	cl.State.Inflight.ResetSendQuota(1)
	cl.State.Inflight.DecreaseSendQuota() // the single slot is in use

	pk := *packets.TPacketData[packets.Publish].Get(packets.TPublishQos1Mqtt5).Packet
	out, err := s.publishToClient(cl, packets.Subscription{Filter: pk.TopicName, Qos: 1}, pk)
	require.ErrorIs(t, err, packets.CodeDisconnect)
	require.NotEqual(t, int64(-1), out.Expiry, "freed quota must send the packet immediately, not queue it")

	stored, ok := cl.State.Inflight.getOutbound(out.PacketID)
	require.True(t, ok)
	require.NotEqual(t, int64(-1), stored.Expiry, "packet must not remain marked as quota-queued")
	require.Equal(t, int32(0), atomic.LoadInt32(&cl.State.Inflight.sendQuota))
}
