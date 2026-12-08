// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !solaris

package mwnetflowreceiver

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/confmap"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"
)

// Mapped fields arrive as attributes, decoded as configured, and a mapping to
// a Datadog default field name replaces the built-in value.
func TestMappingEndToEnd(t *testing.T) {
	cfg := testConfig(t)
	cfg.Listeners[0].Mapping = []MappingConfig{
		{Field: 95, Destination: "application_id", Type: "integer"},
		{Field: 82, Destination: "interface_name", Type: "string"},
		{Field: 56, Destination: "source_mac"}, // hex by default
		{Field: 300, Destination: "vrf_le", Type: "integer", Endianness: "little"},
		// An exporter that puts the real server port in field 228
		// (postNAPTDestinationTransportPort).
		{Field: 228, Destination: "destination.port", Type: "integer"},
	}
	r, sink := startReceiver(t, cfg, true, defaultTick)

	fields := append(append([]tfield{}, baseFields...),
		tfield{95, 4}, tfield{82, 8}, tfield{56, 6}, tfield{300, 2}, tfield{228, 2})
	rec := baseRecord([4]byte{10, 0, 0, 5}, [4]byte{10, 0, 0, 9}, 8080, 100, 1)
	rec[95] = 13
	rec[82] = [4]byte{'G', 'i', '0', '/'} // "Gi0/" followed by NUL padding
	rec[56] = 0x0a0b0c0d0e0f
	rec[300] = 0x0100 // 1 in little endian
	rec[228] = 443
	later := baseRecord([4]byte{10, 0, 0, 5}, [4]byte{10, 0, 0, 9}, 8080, 50, 1)
	later[95] = 99
	later[228] = 443

	send(t, cfg.Listeners[0].Port, templatePacket(10, fields, rec, later))
	require.Eventually(t, func() bool { return r.agg.Received() == 2 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, r.Shutdown(t.Context()))

	all := allRecords(sink)
	require.Len(t, all, 1, "both records merge: destination.port is 443 in both")
	m := all[0]
	assert.Equal(t, "443", strAttr(t, m, "destination.port"), "field 228 replaced the port")
	assert.Equal(t, int64(150), intAttr(t, m, "flow.io.bytes"))
	assert.Equal(t, int64(13), intAttr(t, m, "application_id"), "the first value is kept when records merge")
	assert.Equal(t, "Gi0/", strAttr(t, m, "interface_name"), "NUL padding removed")
	assert.Equal(t, "0a0b0c0d0e0f", strAttr(t, m, "source_mac"))
	assert.Equal(t, int64(1), intAttr(t, m, "vrf_le"))
}

func TestMappingConfig(t *testing.T) {
	cm := confmap.NewFromStringMap(map[string]any{
		"listeners": []any{map[string]any{
			"scheme": "netflow",
			"mapping": []any{
				map[string]any{"field": 95, "destination": "application_id", "type": "integer"},
				map[string]any{"field": 7, "destination": "source.port", "type": "string"},
				map[string]any{"field": 1234, "destination": "rtp_ssrc"},
			},
		}},
	})
	cfg := createDefaultConfig()
	require.NoError(t, cm.Unmarshal(cfg))
	require.NoError(t, cfg.Validate())
	warnings := cfg.applyDefaults()

	ms := cfg.Listeners[0].Mapping
	assert.Equal(t, "integer", ms[1].Type, "a default field keeps its own type")
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "source.port")
	assert.Equal(t, "hex", ms[2].Type, "hex is the default type")
	assert.Equal(t, "big", ms[2].Endianness)
}

func TestMappingValidation(t *testing.T) {
	tests := []struct {
		name    string
		scheme  string
		mapping []MappingConfig
		wantErr string
	}{
		{"sflow", "sflow", []MappingConfig{{Field: 95, Destination: "app"}}, "only for NetFlow v9 / IPFIX"},
		{"no field", "netflow", []MappingConfig{{Destination: "app"}}, "field is required"},
		{"no destination", "netflow", []MappingConfig{{Field: 95}}, "destination is required"},
		{"own attribute", "netflow", []MappingConfig{{Field: 95, Destination: "flow.io.bytes"}}, "sets itself"},
		{"field twice", "netflow", []MappingConfig{{Field: 95, Destination: "a"}, {Field: 95, Destination: "b"}}, "mapped twice"},
		{"destination twice", "netflow", []MappingConfig{{Field: 95, Destination: "a"}, {Field: 96, Destination: "a"}}, "used twice"},
		{"bad type", "netflow", []MappingConfig{{Field: 95, Destination: "a", Type: "float"}}, "type must be"},
		{"bad endianness", "netflow", []MappingConfig{{Field: 95, Destination: "a", Endianness: "middle"}}, "endianness must be"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := createDefaultConfig()
			cfg.Listeners[0].Scheme = tt.scheme
			cfg.Listeners[0].Mapping = tt.mapping
			err := cfg.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// A biflow's reverse flow gets its own copy of the mapped fields, so merging
// one direction never changes the other.
func TestBiflowCopiesExtra(t *testing.T) {
	f := flowFor(map[string]any{"app": int64(1)})
	rev := applyExtras(f, recordExtras{hasInitOctets: true, initOctets: 1, hasRespOctets: true, respOctets: 2}, true)
	require.NotNil(t, rev)
	rev.Extra["app"] = int64(2)
	assert.Equal(t, int64(1), f.Extra["app"])
}

// A mapping to source.mac / destination.mac sets the flow's MACs, as the
// Datadog agent's default fields do.
func TestMappingToMacFields(t *testing.T) {
	cfg := &MappingConfig{Type: mappingTypeInteger, Endianness: endianBig}
	f := &flowagg.Flow{}
	setDefaultField(f, "source.mac", mappedValue{cfg: cfg, raw: []byte{0x00, 0x1b, 0x54, 0xaa, 0x0f, 0x01}})
	setDefaultField(f, "destination.mac", mappedValue{cfg: cfg, raw: []byte{0xf8, 0x75, 0xa4, 0x00, 0x00, 0xfe}})
	assert.Equal(t, uint64(0x001b54aa0f01), f.SrcMac)
	assert.Equal(t, uint64(0xf875a40000fe), f.DstMac)
}
