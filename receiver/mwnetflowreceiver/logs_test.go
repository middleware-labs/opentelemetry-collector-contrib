// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwnetflowreceiver

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"
)

// The backend stores addresses as IPv6, and an empty string fails its whole
// insert, so a missing address is left out. Masks and TCP flags are numbers.
func TestBuildLogsTypes(t *testing.T) {
	flows := []*flowagg.Flow{{
		Exporter: netip.MustParseAddr("192.0.2.1"),
		DstAddr:  netip.MustParseAddr("2001:db8::5"),
		SrcMask:  24,
		DstMask:  64,
		TCPFlags: 0x112, // NS (IPFIX bit 8), ACK, SYN
	}}
	logs := buildLogs(time.Now(), flows, nil)
	require.Equal(t, 1, logs.LogRecordCount())
	r := logs.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0)

	_, ok := r.Attributes().Get(attrSourceAddress)
	assert.False(t, ok, "no source address: left out, not \"\"")
	assert.Equal(t, "2001:db8::5", strAttr(t, r, attrDestinationAddress))
	assert.Equal(t, "192.0.2.1", strAttr(t, r, attrExporterAddress))
	assert.Equal(t, int64(24), intAttr(t, r, attrSrcMask))
	assert.Equal(t, int64(64), intAttr(t, r, attrDstMask))
	assert.Equal(t, int64(0x12), intAttr(t, r, attrTCPFlags), "bits above the first byte are dropped")

	flows[0].Exporter = netip.Addr{}
	r = buildLogs(time.Now(), flows, nil).ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().At(0)
	_, ok = r.Attributes().Get(attrExporterAddress)
	assert.False(t, ok, "no exporter address: left out")
}
