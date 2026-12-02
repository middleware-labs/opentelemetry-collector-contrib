// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwnetflowreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver"

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	defaultNamespace = "default"

	defaultSockets   = 1
	defaultQueueSize = 1_000

	// The Datadog agent's defaults (comp/netflow/common/constants.go and
	// config/def/config.go).
	defaultWorkers              = 1
	defaultFlushInterval        = 5 * time.Minute
	defaultTick                 = 10 * time.Second
	defaultPortRollupThreshold  = 10
	defaultRollupTrackerRefresh = 5 * time.Minute
	defaultBufferSize           = 10_000
	defaultStopTimeout          = 5 * time.Second
)

// Schemes and their default ports, as in the Datadog agent. netflow, ipfix and
// the Datadog flow_type names netflow5 / netflow9 all use the same decoder,
// which reads NetFlow v5, v9 and IPFIX on any port; they differ only by
// default port. sflow5 is the Datadog name of sflow.
var defaultPorts = map[string]int{
	"netflow":  2055,
	"netflow5": 2055,
	"netflow9": 2055,
	"ipfix":    4739,
	"sflow":    6343,
	"sflow5":   6343,
}

// isSFlow tells whether a scheme uses the sFlow decoder.
func isSFlow(scheme string) bool { return scheme == "sflow" || scheme == "sflow5" }

// Config is the receiver's configuration.
type Config struct {
	// Namespace is part of each exporter's device ID, <namespace>:<exporter
	// ip>, the same ID the mwsnmp receiver gives the device, so flows can be
	// joined to its device and interfaces. A listener can override it.
	Namespace string `mapstructure:"namespace"`

	// Listeners are the UDP sockets flows are received on. All of them feed
	// one aggregator.
	Listeners []ListenerConfig `mapstructure:"listeners"`

	Aggregation AggregationConfig `mapstructure:"aggregation"`

	// ReverseDNSEnrichmentEnabled resolves private source and destination
	// addresses to hostnames (PTR lookups through the host's resolver, cached
	// for 24 h, at most 1000 lookups per second), as the Datadog agent's
	// reverse_dns_enrichment_enabled does. Public addresses are not looked up.
	ReverseDNSEnrichmentEnabled bool `mapstructure:"reverse_dns_enrichment_enabled"`

	// StopTimeout is how long shutdown waits for the listeners to stop, as
	// the Datadog agent's stop_timeout. After it, shutdown goes on: packets
	// still being decoded are dropped and the held flows are sent.
	StopTimeout time.Duration `mapstructure:"stop_timeout"`
}

// ListenerConfig is one UDP listener.
type ListenerConfig struct {
	// Scheme is netflow (NetFlow v5, v9 and IPFIX), ipfix (the same, default
	// port 4739) or sflow. The Datadog flow_type names netflow5, netflow9 and
	// sflow5 are accepted too.
	Scheme    string `mapstructure:"scheme"`
	Hostname  string `mapstructure:"hostname"`
	Port      int    `mapstructure:"port"`
	Sockets   int    `mapstructure:"sockets"`
	Workers   int    `mapstructure:"workers"`
	QueueSize int    `mapstructure:"queue_size"`
	Namespace string `mapstructure:"namespace"`
	// EnableBiflowParsing splits a bidirectional NetFlow v9 / IPFIX record
	// (initiator and responder octets, fields 231/232 and packets 298/299, as
	// Cisco ASA NSEL sends) into two flows, one per direction, as the Datadog
	// agent's enable_biflow_parsing does.
	EnableBiflowParsing bool `mapstructure:"enable_biflow_parsing"`
	// Mapping collects more NetFlow v9 / IPFIX fields (see MappingConfig).
	Mapping []MappingConfig `mapstructure:"mapping"`
}

// AggregationConfig sets how flows are merged before they are sent.
type AggregationConfig struct {
	// FlushInterval is how often each flow key is sent. Every record of a key
	// seen in one interval is merged into one log record.
	FlushInterval time.Duration `mapstructure:"flush_interval"`
	// FlowContextTTL is how long an idle key is remembered after its last
	// send. 0 means one flush interval.
	FlowContextTTL time.Duration `mapstructure:"flow_context_ttl"`
	// PortRollupThreshold: when one side of an address pair is seen with this
	// many different ports of the other side, the other side's port becomes
	// -1 and those flows merge.
	PortRollupThreshold int  `mapstructure:"port_rollup_threshold"`
	PortRollupDisabled  bool `mapstructure:"port_rollup_disabled"`
	// RollupTrackerRefreshInterval: ports not seen for one to two of these
	// intervals are forgotten by the port rollup.
	RollupTrackerRefreshInterval time.Duration `mapstructure:"rollup_tracker_refresh_interval"`
	// MaxFlowsPerFlushInterval keeps only the N biggest flows (by bytes) per
	// flush interval. 0 keeps all.
	MaxFlowsPerFlushInterval int `mapstructure:"max_flows_per_flush_interval"`
	// BufferSize is the number of decoded flows queued between the listeners
	// and the aggregator, as the Datadog agent's aggregator_buffer_size. When
	// it is full, the listeners wait, and their own queues (queue_size) fill
	// and drop packets.
	BufferSize int `mapstructure:"buffer_size"`
}

func createDefaultConfig() *Config {
	return &Config{
		Namespace: defaultNamespace,
		Listeners: []ListenerConfig{{Scheme: "netflow"}},
		Aggregation: AggregationConfig{
			FlushInterval:                defaultFlushInterval,
			PortRollupThreshold:          defaultPortRollupThreshold,
			RollupTrackerRefreshInterval: defaultRollupTrackerRefresh,
		},
	}
}

// applyDefaults fills in what was left empty. It returns warnings to log, for
// mapping types it had to change.
func (cfg *Config) applyDefaults() []string {
	var warnings []string
	if cfg.Namespace == "" {
		cfg.Namespace = defaultNamespace
	}
	if cfg.StopTimeout == 0 {
		cfg.StopTimeout = defaultStopTimeout
	}
	for i := range cfg.Listeners {
		l := &cfg.Listeners[i]
		if l.Port == 0 {
			l.Port = defaultPorts[l.Scheme]
		}
		if l.Sockets == 0 {
			l.Sockets = defaultSockets
		}
		if l.Workers == 0 {
			l.Workers = defaultWorkers
		}
		if l.QueueSize == 0 {
			l.QueueSize = defaultQueueSize
		}
		if l.Namespace == "" {
			l.Namespace = cfg.Namespace
		}
		for _, w := range applyMappingDefaults(l.Mapping) {
			warnings = append(warnings, fmt.Sprintf("listeners[%d]: %s", i, w))
		}
	}
	a := &cfg.Aggregation
	if a.FlushInterval == 0 {
		a.FlushInterval = defaultFlushInterval
	}
	if a.FlowContextTTL == 0 {
		a.FlowContextTTL = a.FlushInterval
	}
	if a.PortRollupThreshold == 0 {
		a.PortRollupThreshold = defaultPortRollupThreshold
	}
	if a.RollupTrackerRefreshInterval == 0 {
		a.RollupTrackerRefreshInterval = defaultRollupTrackerRefresh
	}
	if a.BufferSize == 0 {
		a.BufferSize = defaultBufferSize
	}
	return warnings
}

// Validate checks the configuration.
func (cfg *Config) Validate() error {
	var errs []error
	if len(cfg.Listeners) == 0 {
		errs = append(errs, errors.New("at least one listener is required"))
	}
	if err := validateNamespace(cfg.Namespace); err != nil {
		errs = append(errs, err)
	}
	seen := map[string]bool{}
	for i, l := range cfg.Listeners {
		if _, ok := defaultPorts[l.Scheme]; !ok {
			errs = append(errs, fmt.Errorf("listeners[%d]: scheme must be netflow, ipfix or sflow (or netflow5, netflow9, sflow5), got %q", i, l.Scheme))
		}
		if l.Port < 0 || l.Port > 65535 {
			errs = append(errs, fmt.Errorf("listeners[%d]: port %d is out of range", i, l.Port))
		}
		if l.Sockets < 0 || l.Workers < 0 || l.QueueSize < 0 {
			errs = append(errs, fmt.Errorf("listeners[%d]: sockets, workers and queue_size must not be negative", i))
		}
		if err := validateNamespace(l.Namespace); err != nil {
			errs = append(errs, fmt.Errorf("listeners[%d]: %w", i, err))
		}
		if err := validateMappings(l.Scheme, l.Mapping); err != nil {
			errs = append(errs, fmt.Errorf("listeners[%d]: %w", i, err))
		}
		addr := fmt.Sprintf("%s:%d", l.Hostname, l.Port)
		if l.Port != 0 && seen[addr] {
			errs = append(errs, fmt.Errorf("listeners[%d]: %s is used by another listener", i, addr))
		}
		seen[addr] = true
	}
	a := cfg.Aggregation
	if a.FlushInterval < 0 || (a.FlushInterval > 0 && a.FlushInterval < defaultTick) {
		errs = append(errs, fmt.Errorf("aggregation.flush_interval must be at least %s", defaultTick))
	}
	if a.FlowContextTTL < 0 || a.RollupTrackerRefreshInterval < 0 {
		errs = append(errs, errors.New("aggregation durations must not be negative"))
	}
	if a.PortRollupThreshold < 0 {
		errs = append(errs, errors.New("aggregation.port_rollup_threshold must not be negative"))
	}
	if a.MaxFlowsPerFlushInterval < 0 {
		errs = append(errs, errors.New("aggregation.max_flows_per_flush_interval must not be negative"))
	}
	if a.BufferSize < 0 {
		errs = append(errs, errors.New("aggregation.buffer_size must not be negative"))
	}
	if cfg.StopTimeout < 0 {
		errs = append(errs, errors.New("stop_timeout must not be negative"))
	}
	return errors.Join(errs...)
}

// validateNamespace applies the mwsnmp receiver's rule, so both receivers
// accept the same namespaces. Empty means the default.
func validateNamespace(ns string) error {
	if len(ns) > 100 {
		return errors.New("namespace is longer than 100 characters")
	}
	if strings.ContainsAny(ns, "<>") || strings.ContainsFunc(ns, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("namespace %q contains a control character, < or >", ns)
	}
	return nil
}
