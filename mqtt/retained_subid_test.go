package mqtt

import (
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

// A retained PUBLISH delivered for a new subscription must carry the
// Subscription Identifier supplied in the SUBSCRIBE packet [MQTT-3.3.4-3].
// SUBSCRIBE decoding stores it in the singular Subscription.Identifier field;
// the retained path must normalize it just like the live publish path does.
func TestPublishRetainedToClientWithSubscriptionIdentifier(t *testing.T) {
	s := newServer()
	cl, r, w := newTestClient()
	cl.Properties.ProtocolVersion = 5
	s.Clients.Add(cl)

	sub := packets.Subscription{Filter: "a/b/c", Identifier: 7}
	subbed, count := s.Topics.Subscribe(cl.ID, sub)
	require.True(t, subbed)
	require.Equal(t, 1, count)

	retained := s.Topics.RetainMessage(*packets.TPacketData[packets.Publish].Get(packets.TPublishRetainMqtt5).Packet)
	require.Equal(t, int64(1), retained)

	go func() {
		s.publishRetainedToClient(cl, sub, false)
		time.Sleep(time.Millisecond)
		_ = w.Close()
	}()

	buf, err := io.ReadAll(r)
	require.NoError(t, err)
	require.NotEmpty(t, buf, "a retained PUBLISH should be delivered")

	fh := packets.FixedHeader{}
	require.NoError(t, fh.Decode(buf[0]))
	remaining, headerBytes, err := packets.DecodeLength(bytes.NewReader(buf[1:]))
	require.NoError(t, err)
	fh.Remaining = remaining
	out := packets.Packet{ProtocolVersion: 5, FixedHeader: fh}
	require.NoError(t, out.PublishDecode(buf[1+headerBytes:]))
	require.Equal(t, []int{7}, out.Properties.SubscriptionIdentifier,
		"retained PUBLISH must include the subscription identifier from SUBSCRIBE")
}
