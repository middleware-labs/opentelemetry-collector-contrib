// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !solaris

package mwnetflowreceiver

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/receiver/receivertest"
)

func TestDefaults(t *testing.T) {
	cfg := createDefaultConfig()
	require.NoError(t, cfg.Validate())
	cfg.applyDefaults()
	assert.Equal(t, "default", cfg.Namespace)
	require.Len(t, cfg.Listeners, 1)
	l := cfg.Listeners[0]
	assert.Equal(t, "netflow", l.Scheme)
	assert.Equal(t, 2055, l.Port)
	assert.Equal(t, 1, l.Sockets)
	assert.Equal(t, 1, l.Workers, "the Datadog agent's default")
	assert.Equal(t, 1000, l.QueueSize)
	assert.Equal(t, "default", l.Namespace)
	a := cfg.Aggregation
	assert.Equal(t, 5*time.Minute, a.FlushInterval)
	assert.Equal(t, 5*time.Minute, a.FlowContextTTL, "the TTL defaults to the flush interval")
	assert.Equal(t, 10, a.PortRollupThreshold)
	assert.Equal(t, 5*time.Minute, a.RollupTrackerRefreshInterval)
	assert.Zero(t, a.MaxFlowsPerFlushInterval)
	assert.Equal(t, 10_000, a.BufferSize)
	assert.Equal(t, 5*time.Second, cfg.StopTimeout)
}

// Default ports follow the Datadog agent's flow types, whose names are accepted
// too.
func TestSchemeDefaultPorts(t *testing.T) {
	for scheme, port := range map[string]int{
		"netflow": 2055, "netflow5": 2055, "netflow9": 2055,
		"ipfix": 4739, "sflow": 6343, "sflow5": 6343,
	} {
		cfg := createDefaultConfig()
		cfg.Listeners[0].Scheme = scheme
		require.NoError(t, cfg.Validate(), scheme)
		cfg.applyDefaults()
		assert.Equal(t, port, cfg.Listeners[0].Port, scheme)
	}
	cfg := createDefaultConfig()
	cfg.Listeners[0].Scheme = "sflow5"
	cfg.Listeners[0].Mapping = []MappingConfig{{Field: 95, Destination: "app"}}
	require.ErrorContains(t, cfg.Validate(), "not sFlow")
}

func TestUnmarshal(t *testing.T) {
	cfg := createDefaultConfig()
	cm := confmap.NewFromStringMap(map[string]any{
		"namespace": "site-a",
		"listeners": []any{
			map[string]any{"scheme": "netflow", "port": 9995},
			map[string]any{"scheme": "sflow", "namespace": "site-b", "workers": 4},
		},
		"aggregation": map[string]any{
			"flush_interval":               "1m",
			"port_rollup_threshold":        20,
			"max_flows_per_flush_interval": 500,
		},
	})
	require.NoError(t, cm.Unmarshal(cfg))
	require.NoError(t, cfg.Validate())
	cfg.applyDefaults()
	assert.Equal(t, 9995, cfg.Listeners[0].Port)
	assert.Equal(t, "site-a", cfg.Listeners[0].Namespace)
	assert.Equal(t, 6343, cfg.Listeners[1].Port, "sflow default port")
	assert.Equal(t, "site-b", cfg.Listeners[1].Namespace)
	assert.Equal(t, 4, cfg.Listeners[1].Workers)
	assert.Equal(t, time.Minute, cfg.Aggregation.FlushInterval)
	assert.Equal(t, time.Minute, cfg.Aggregation.FlowContextTTL)
	assert.Equal(t, 20, cfg.Aggregation.PortRollupThreshold)
	assert.Equal(t, 500, cfg.Aggregation.MaxFlowsPerFlushInterval)
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{"no listener", func(c *Config) { c.Listeners = nil }, "at least one listener"},
		{"bad scheme", func(c *Config) { c.Listeners[0].Scheme = "jflow" }, "scheme must be netflow, ipfix or sflow"},
		{"negative buffer", func(c *Config) { c.Aggregation.BufferSize = -1 }, "buffer_size"},
		{"negative stop timeout", func(c *Config) { c.StopTimeout = -time.Second }, "stop_timeout"},
		{"bad port", func(c *Config) { c.Listeners[0].Port = 70000 }, "out of range"},
		{"same port twice", func(c *Config) {
			c.Listeners = []ListenerConfig{{Scheme: "netflow", Port: 2055}, {Scheme: "sflow", Port: 2055}}
		}, "used by another listener"},
		{"bad namespace", func(c *Config) { c.Namespace = "a<b" }, "namespace"},
		{"long namespace", func(c *Config) { c.Namespace = strings.Repeat("x", 101) }, "longer than 100"},
		{"short flush interval", func(c *Config) { c.Aggregation.FlushInterval = time.Second }, "at least 10s"},
		{"negative top-n", func(c *Config) { c.Aggregation.MaxFlowsPerFlushInterval = -1 }, "max_flows_per_flush_interval"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := createDefaultConfig()
			tt.mutate(cfg)
			err := cfg.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestFactoryLifecycle(t *testing.T) {
	f := NewFactory()
	assert.Equal(t, "mwnetflow", f.Type().String())
	cfg := f.CreateDefaultConfig().(*Config)
	cfg.Listeners[0].Hostname = "127.0.0.1"
	cfg.Listeners[0].Port = freeUDPPort(t)
	r, err := f.CreateLogs(t.Context(), receivertest.NewNopSettings(componentType), cfg, &consumertest.LogsSink{})
	require.NoError(t, err)
	require.NoError(t, r.Start(t.Context(), componenttest.NewNopHost()))
	require.NoError(t, r.Shutdown(t.Context()))
	require.NoError(t, r.Shutdown(t.Context()), "a second shutdown is harmless")
}

func TestShutdownWithoutStart(t *testing.T) {
	f := NewFactory()
	r, err := f.CreateLogs(t.Context(), receivertest.NewNopSettings(componentType), f.CreateDefaultConfig(), &consumertest.LogsSink{})
	require.NoError(t, err)
	require.NoError(t, r.Shutdown(t.Context()))
}
