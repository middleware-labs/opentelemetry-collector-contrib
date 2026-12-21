// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwnetflowreceiver

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The formats are the Datadog agent's (comp/netflow/format).
func TestDatadogFormats(t *testing.T) {
	assert.Equal(t, "*", portString(-1))
	assert.Equal(t, "0", portString(0))
	assert.Equal(t, "443", portString(443))

	assert.Equal(t, "CS0", dscpName(0))
	assert.Equal(t, "EF", dscpName(46<<2))
	assert.Equal(t, "AF41", dscpName(34<<2|1), "the 2 ECN bits are ignored")
	assert.Equal(t, "DSCP-5", dscpName(5<<2))

	assert.Equal(t, "netflow5", getFlowTypeName(2))
	assert.Equal(t, "netflow9", getFlowTypeName(3))
	assert.Equal(t, "ipfix", getFlowTypeName(4))
	assert.Equal(t, "sflow5", getFlowTypeName(1))
}
