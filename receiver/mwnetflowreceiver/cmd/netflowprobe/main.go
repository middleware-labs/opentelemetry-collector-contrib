// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !solaris

// netflowprobe runs the mwnetflow receiver on its own and prints what it would
// send: one line per flush with the merge ratio, and with -records one line
// per merged flow. Use it to check an exporter or a configuration without a
// collector:
//
//	netflowprobe -listen 0.0.0.0:2055 -flush 1m -records
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"syscall"
	"time"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/receiver"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver"
)

func main() {
	listen := flag.String("listen", "0.0.0.0:2055", "UDP address to listen on")
	scheme := flag.String("scheme", "netflow", "netflow (v5, v9, IPFIX) or sflow")
	flush := flag.Duration("flush", 5*time.Minute, "flush interval")
	namespace := flag.String("namespace", "default", "device namespace")
	topN := flag.Int("top", 0, "max flows per flush interval (0: all)")
	records := flag.Bool("records", false, "print every merged flow as a JSON line")
	duration := flag.Duration("duration", 0, "stop after this long (0: until interrupted)")
	debug := flag.Bool("debug", false, "receiver debug logs")
	rdns := flag.Bool("rdns", false, "reverse DNS enrichment of private addresses")
	biflow := flag.Bool("biflow", false, "split bidirectional NetFlow v9 / IPFIX records")
	flag.Parse()

	opts := options{rdns: *rdns, biflow: *biflow}
	if err := run(*listen, *scheme, *flush, *namespace, *topN, *records, *duration, *debug, opts); err != nil {
		fmt.Fprintln(os.Stderr, "netflowprobe:", err)
		os.Exit(1)
	}
}

type options struct{ rdns, biflow bool }

func run(listen, scheme string, flush time.Duration, namespace string, topN int, printRecords bool, duration time.Duration, debug bool, opts options) error {
	host, portStr, err := net.SplitHostPort(listen)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return err
	}

	f := mwnetflowreceiver.NewFactory()
	cm := map[string]any{
		"namespace":                      namespace,
		"reverse_dns_enrichment_enabled": opts.rdns,
		"listeners": []any{map[string]any{
			"scheme": scheme, "hostname": host, "port": port, "enable_biflow_parsing": opts.biflow,
		}},
		"aggregation": map[string]any{
			"flush_interval":               flush.String(),
			"max_flows_per_flush_interval": topN,
		},
	}
	cfg := f.CreateDefaultConfig()
	if uErr := confmap.NewFromStringMap(cm).Unmarshal(cfg); uErr != nil {
		return uErr
	}

	logCfg := zap.NewProductionConfig()
	if debug {
		logCfg.Level = zap.NewAtomicLevelAt(zap.DebugLevel)
	}
	logger, err := logCfg.Build()
	if err != nil {
		return err
	}
	// The receiver's own counters, read back to print the merge ratio.
	reader := sdkmetric.NewManualReader()
	set := receiver.Settings{
		ID: component.NewID(f.Type()),
		TelemetrySettings: component.TelemetrySettings{
			Logger:         logger,
			MeterProvider:  sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)),
			TracerProvider: tracenoop.NewTracerProvider(),
		},
		BuildInfo: component.NewDefaultBuildInfo(),
	}

	start := time.Now()
	sink, err := consumer.NewLogs(func(_ context.Context, ld plog.Logs) error {
		report(ld, start, printRecords, flowsReceived(reader))
		return nil
	})
	if err != nil {
		return err
	}
	r, err := f.CreateLogs(context.Background(), set, cfg, sink)
	if err != nil {
		return err
	}
	if err := r.Start(context.Background(), nil); err != nil {
		return err
	}
	fmt.Printf("listening on %s (%s), flush interval %s\n", listen, scheme, flush)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, duration)
		defer cancel()
	}
	<-ctx.Done()
	fmt.Println("stopping: flushing every flow still held")
	return r.Shutdown(context.Background())
}

// report prints one summary line per flush and, optionally, the records.
func report(ld plog.Logs, start time.Time, printRecords bool, received int64) {
	type row struct {
		key   string
		bytes int64
	}
	var rows []row
	var total, sampled int64
	rolled := 0
	rl := ld.ResourceLogs()
	for i := 0; i < rl.Len(); i++ {
		sl := rl.At(i).ScopeLogs()
		for j := 0; j < sl.Len(); j++ {
			lr := sl.At(j).LogRecords()
			for k := 0; k < lr.Len(); k++ {
				rec := lr.At(k)
				attrs := rec.Attributes().AsRaw()
				b, _ := attrs["flow.io.bytes"].(int64)
				rate, _ := attrs["flow.sampling_rate"].(int64)
				total += b
				sampled += b * max(rate, 1)
				if attrs["source.port"] == int64(-1) || attrs["destination.port"] == int64(-1) {
					rolled++
				}
				rows = append(rows, row{fmt.Sprintf("%v:%v -> %v:%v %v", attrs["source.address"], attrs["source.port"], attrs["destination.address"], attrs["destination.port"], attrs["network.transport"]), b})
				if printRecords {
					out := map[string]any{"event": rec.EventName(), "timestamp": rec.Timestamp().AsTime().Format(time.RFC3339Nano), "attributes": attrs}
					line, _ := json.Marshal(out)
					fmt.Println(string(line))
				}
			}
		}
	}
	sort.Slice(rows, func(a, b int) bool { return rows[a].bytes > rows[b].bytes })
	top := ""
	if len(rows) > 0 {
		top = fmt.Sprintf(" top: %s %d B", rows[0].key, rows[0].bytes)
	}
	fmt.Printf("%s +%s flush: %d records, %d bytes (%d sampling-adjusted), %d with a rolled-up port; %d raw flows received so far;%s\n",
		time.Now().UTC().Format("15:04:05"), time.Since(start).Round(time.Second), len(rows), total, sampled, rolled, received, top)
}

// flowsReceived reads the receiver's flows_received counter.
func flowsReceived(reader *sdkmetric.ManualReader) int64 {
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		return -1
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "otelcol_receiver_mwnetflow_flows_received" {
				continue
			}
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
				total := int64(0)
				for _, dp := range sum.DataPoints {
					total += dp.Value
				}
				return total
			}
		}
	}
	return 0
}
