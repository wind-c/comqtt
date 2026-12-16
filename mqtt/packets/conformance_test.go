// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package packets

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDisconnectDecodeReasonCodeOnly(t *testing.T) {
	pk := Packet{
		ProtocolVersion: 5,
		FixedHeader:     FixedHeader{Type: Disconnect, Remaining: 1},
	}
	require.NoError(t, pk.DisconnectDecode([]byte{CodeDisconnectWillMessage.Code}))
	require.Equal(t, CodeDisconnectWillMessage.Code, pk.ReasonCode)
}

func TestReasonCodeValidDisconnect(t *testing.T) {
	for _, b := range []byte{
		CodeSuccess.Code,
		CodeDisconnectWillMessage.Code,
		ErrUnspecifiedError.Code,
		ErrProtocolViolation.Code,
		ErrTopicAliasInvalid.Code,
		ErrWildcardSubscriptionsNotSupported.Code,
	} {
		pk := Packet{FixedHeader: FixedHeader{Type: Disconnect}, ReasonCode: b}
		require.True(t, pk.ReasonCodeValid(), "reason code 0x%02x should be valid", b)
	}
	pk := Packet{FixedHeader: FixedHeader{Type: Disconnect}, ReasonCode: 0xFF}
	require.False(t, pk.ReasonCodeValid())
}
