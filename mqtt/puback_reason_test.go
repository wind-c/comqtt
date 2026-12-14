package mqtt

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

func TestProcessPublishPubackReasonCodeWithUserProperties(t *testing.T) {
	s := newServer()
	require.NoError(t, s.Serve())
	defer s.Close()

	cl, r, w := newTestClient()
	cl.Properties.ProtocolVersion = 5
	s.Clients.Add(cl)
	defer w.Close()

	type readResult struct {
		raw []byte
		err error
	}
	ch := make(chan readResult, 1)
	go func() {
		buf := make([]byte, 256)
		n, err := r.Read(buf)
		ch <- readResult{raw: append([]byte(nil), buf[:n]...), err: err}
	}()

	pk := *packets.TPacketData[packets.Publish].Get(packets.TPublishQos1Mqtt5).Packet
	require.NoError(t, s.processPublish(cl, pk))

	res := <-ch
	require.NoError(t, res.err)
	require.NotEmpty(t, res.raw)
	require.Equal(t, byte(packets.Puback<<4), res.raw[0])

	fh := packets.FixedHeader{}
	require.NoError(t, fh.Decode(res.raw[0]))
	remaining, headerBytes, err := packets.DecodeLength(bytes.NewReader(res.raw[1:]))
	require.NoError(t, err)
	fh.Remaining = remaining

	ack := packets.Packet{ProtocolVersion: 5, FixedHeader: fh}
	require.NoError(t, ack.PubackDecode(res.raw[1+headerBytes:]))
	require.Equal(t, packets.CodeSuccess.Code, ack.ReasonCode, "PUBACK Reason Code must be 0x00 for a successful QoS 1 PUBLISH")
}
