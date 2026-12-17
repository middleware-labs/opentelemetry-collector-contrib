// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwnetflowreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver"

import (
	"context"
	"errors"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"
)

var (
	errorKindTemplate = attribute.String("kind", "template_not_found")
	errorKindDecode   = attribute.String("kind", "decode")
)

// telemetry is the receiver's own metrics, sent through the collector's
// internal telemetry. flows_received / flows_flushed is the merge ratio.
type telemetry struct {
	flowsReceived  metric.Int64Counter
	flowsFlushed   metric.Int64Counter
	flowsDropped   metric.Int64Counter
	packetsDropped metric.Int64Counter
	decodeErrors   metric.Int64Counter
	flowContexts   metric.Int64Gauge
	bufferLength   metric.Int64Gauge
}

func newTelemetry(m metric.Meter) (*telemetry, error) {
	var errs []error
	counter := func(name, desc string) metric.Int64Counter {
		c, err := m.Int64Counter(name, metric.WithDescription(desc), metric.WithUnit("{record}"))
		errs = append(errs, err)
		return c
	}
	t := &telemetry{
		flowsReceived:  counter("otelcol_receiver_mwnetflow_flows_received", "Flow records decoded from exporters."),
		flowsFlushed:   counter("otelcol_receiver_mwnetflow_flows_flushed", "Merged flow records sent as log records."),
		flowsDropped:   counter("otelcol_receiver_mwnetflow_flows_dropped", "Merged flow records dropped by max_flows_per_flush_interval."),
		packetsDropped: counter("otelcol_receiver_mwnetflow_packets_dropped", "Packets dropped because a listener queue was full."),
		decodeErrors:   counter("otelcol_receiver_mwnetflow_decode_errors", "Packets that could not be decoded."),
	}
	g, err := m.Int64Gauge("otelcol_receiver_mwnetflow_flow_contexts",
		metric.WithDescription("Flow keys held by the aggregator."), metric.WithUnit("{key}"))
	errs = append(errs, err)
	t.flowContexts = g
	b, err := m.Int64Gauge("otelcol_receiver_mwnetflow_buffer_length",
		metric.WithDescription("Decoded flows waiting in the buffer for the aggregator (aggregation.buffer_size)."), metric.WithUnit("{record}"))
	errs = append(errs, err)
	t.bufferLength = b
	return t, errors.Join(errs...)
}

func (t *telemetry) recordFlush(ctx context.Context, s flowagg.FlushStats, bufferLength int) {
	t.bufferLength.Record(ctx, int64(bufferLength))
	t.flowsFlushed.Add(ctx, int64(s.Flushed))
	if s.DroppedByTopN > 0 {
		t.flowsDropped.Add(ctx, int64(s.DroppedByTopN))
	}
	t.flowContexts.Record(ctx, int64(s.FlowContexts))
}
