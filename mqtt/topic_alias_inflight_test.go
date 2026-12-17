// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2023 mochi-mqtt, mochi-co
// SPDX-FileContributor: mochi-co

package mqtt

import (
	"testing"

	"github.com/wind-c/comqtt/v2/mqtt/packets"
	"github.com/stretchr/testify/require"
)

// TestPublishToClientInflightKeepsFullTopicWhenTopicAliasUsed verifies that the
// packet queued in inflight always retains the full topic name and carries no
// Topic Alias, even when the wire copy is alias-compressed for the current
// connection. Topic Alias mappings are connection-scoped [MQTT-3.3.2-7]; a
// resumed session may be resent on a connection with Topic Alias Maximum = 0
// [MQTT-3.1.2-27], which must receive the full topic name rather than a stale
// alias with an empty topic.
func TestPublishToClientInflightKeepsFullTopicWhenTopicAliasUsed(t *testing.T) {
	s := newServer()
	cl, _, _ := newTestClient()
	cl.Properties.ProtocolVersion = 5
	cl.Properties.Props.TopicAliasMaximum = 5
	cl.Net.Conn = nil // offline: packet is queued in inflight, not written to the wire

	pkx := *packets.TPacketData[packets.Publish].Get(packets.TPublishQos1Mqtt5).Packet
	topic := pkx.TopicName
	require.NotEmpty(t, topic)

	// Two publishes to the same topic. The second establishes the alias on the
	// wire (out.TopicName is blanked), but both inflight entries must stay alias-free.
	sub := packets.Subscription{Filter: topic, Qos: 1}
	_, err := s.publishToClient(cl, sub, pkx)
	require.ErrorIs(t, err, packets.CodeDisconnect)
	_, err = s.publishToClient(cl, sub, pkx)
	require.ErrorIs(t, err, packets.CodeDisconnect)

	require.Equal(t, 2, cl.State.Inflight.Len())
	for _, p := range cl.State.Inflight.GetAll(false) {
		require.Equal(t, topic, p.TopicName, "inflight packet must retain the full topic name")
		require.Equal(t, uint16(0), p.Properties.TopicAlias, "inflight packet must not carry a Topic Alias")
		require.False(t, p.Properties.TopicAliasFlag, "inflight packet must not set TopicAliasFlag")
	}

	// The alias was still registered for the current connection (wire optimization intact).
	alias, exists := cl.State.TopicAliases.Outbound.Set(topic)
	require.True(t, exists)
	require.NotZero(t, alias)
}
