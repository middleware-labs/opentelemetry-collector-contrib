// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwnetflowreceiver

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The formats are the Datadog agent's (comp/netflow/format).
func TestDatadogFormats(t *testing.T) {
	assert.Equal(t, "*", portString(-1))
	assert.Equal(t, "0", portString(0))
	assert.Equal(t, "443", portString(443))

	assert.Equal(t, "133.153.208.0/20", cidr(netip.MustParseAddr("133.153.216.136"), 20))
	assert.Equal(t, "0.0.0.0/2", cidr(netip.MustParseAddr("7.112.34.157"), 2))
	assert.Equal(t, "0.0.0.0/0", cidr(netip.MustParseAddr("10.1.2.3"), 0))
	assert.Equal(t, "2001:db8::/32", cidr(netip.MustParseAddr("2001:db8:1::5"), 32))
	assert.Equal(t, "/24", cidr(netip.Addr{}, 24), "no address")
	assert.Equal(t, "/40", cidr(netip.MustParseAddr("10.1.2.3"), 40), "longer than the address")

	assert.Nil(t, tcpFlagList(0))
	assert.Equal(t, []string{"SYN", "ACK"}, tcpFlagList(0x12))
	assert.Equal(t, []string{"FIN", "SYN", "RST", "PSH", "ACK", "URG"}, tcpFlagList(0xff), "ECE and CWR are not named")

	assert.Equal(t, "CS0", dscpName(0))
	assert.Equal(t, "EF", dscpName(46<<2))
	assert.Equal(t, "AF41", dscpName(34<<2|1), "the 2 ECN bits are ignored")
	assert.Equal(t, "DSCP-5", dscpName(5<<2))

	assert.Equal(t, "netflow5", getFlowTypeName(2))
	assert.Equal(t, "netflow9", getFlowTypeName(3))
	assert.Equal(t, "ipfix", getFlowTypeName(4))
	assert.Equal(t, "sflow5", getFlowTypeName(1))
}
