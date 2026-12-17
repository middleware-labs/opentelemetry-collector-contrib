// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwsnmptrapreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmptrapreceiver"

import (
	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var (
	reasonCommunity = attribute.String("reason", "unknown_community_string")
	reasonQueueFull = attribute.String("reason", "queue_full")
	reasonMalformed = attribute.String("reason", "malformed")
	reasonPipeline  = attribute.String("reason", "pipeline_error")
)

// telemetry is the receiver's own metrics, like the Datadog agent's
// datadog.snmp_traps.* (received, invalid_packet, traps_not_enriched,
// vars_not_enriched).
type telemetry struct {
	received         metric.Int64Counter
	emitted          metric.Int64Counter
	dropped          metric.Int64Counter
	trapsNotEnriched metric.Int64Counter
	varsNotEnriched  metric.Int64Counter
}

func newTelemetry(m metric.Meter) (*telemetry, error) {
	var errs []error
	counter := func(name, desc, unit string) metric.Int64Counter {
		c, err := m.Int64Counter(name, metric.WithDescription(desc), metric.WithUnit(unit))
		errs = append(errs, err)
		return c
	}
	t := &telemetry{
		received: counter("otelcol_receiver_mwsnmptrap_received",
			"Notifications received, by snmp_version.", "{notification}"),
		emitted: counter("otelcol_receiver_mwsnmptrap_emitted",
			"Notifications sent down the pipeline as log records.", "{notification}"),
		dropped: counter("otelcol_receiver_mwsnmptrap_dropped",
			"Notifications dropped, by reason (unknown_community_string, queue_full, malformed, pipeline_error).", "{notification}"),
		trapsNotEnriched: counter("otelcol_receiver_mwsnmptrap_traps_not_enriched",
			"Notifications whose trap OID is in no traps database.", "{notification}"),
		varsNotEnriched: counter("otelcol_receiver_mwsnmptrap_vars_not_enriched",
			"Variables whose OID is in no traps database.", "{variable}"),
	}
	return t, errors.Join(errs...)
}
