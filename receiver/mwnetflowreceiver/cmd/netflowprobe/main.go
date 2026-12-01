// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !solaris

// netflowprobe runs the mwnetflow receiver on its own and prints what it would
// send: one line per flush with the merge ratio, and with -records one line
// per merged flow. Use it to check an exporter or a configuration without a
// collector:
//
//	netflowprobe -listen 0.0.0.0:2055 -flush 1m -records
//
// For load tests, -quiet skips the per-flush report, -stats prints the
// receiver's own counters on a timer, and -otlp-endpoint encodes each flush as
// gzip-compressed OTLP and POSTs it, as the collector's otlphttp exporter
// would, so the cost of sending is part of the measurement:
//
//	netflowprobe -listeners netflow@0.0.0.0:2055,ipfix@0.0.0.0:4739 -quiet -stats 10s -otlp-endpoint http://sink:8080/v1/logs
package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/receiver"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver"
)

type options struct {
	listeners    []listener
	flush        time.Duration
	namespace    string
	topN         int
	records      bool
	quiet        bool
	stats        time.Duration
	otlpEndpoint string
	duration     time.Duration
	debug        bool
	rdns         bool
	biflow       bool
}

type listener struct {
	scheme string
	host   string
	port   int
}

func main() {
	var o options
	listen := flag.String("listen", "0.0.0.0:2055", "UDP address to listen on (with -scheme)")
	scheme := flag.String("scheme", "netflow", "netflow, ipfix or sflow (with -listen)")
	listeners := flag.String("listeners", "", "comma-separated scheme@host:port listeners; replaces -listen and -scheme")
	flag.DurationVar(&o.flush, "flush", 5*time.Minute, "flush interval")
	flag.StringVar(&o.namespace, "namespace", "default", "device namespace")
	flag.IntVar(&o.topN, "top", 0, "max flows per flush interval (0: all)")
	flag.BoolVar(&o.records, "records", false, "print every merged flow as a JSON line")
	flag.BoolVar(&o.quiet, "quiet", false, "no per-flush report (load tests)")
	flag.DurationVar(&o.stats, "stats", 0, "print the receiver's counters this often (0: never)")
	flag.StringVar(&o.otlpEndpoint, "otlp-endpoint", "", "POST each flush as gzip OTLP/HTTP protobuf to this URL")
	flag.DurationVar(&o.duration, "duration", 0, "stop after this long (0: until interrupted)")
	flag.BoolVar(&o.debug, "debug", false, "receiver debug logs")
	flag.BoolVar(&o.rdns, "rdns", false, "reverse DNS enrichment of private addresses")
	flag.BoolVar(&o.biflow, "biflow", false, "split bidirectional NetFlow v9 / IPFIX records")
	flag.Parse()

	spec := *listeners
	if spec == "" {
		spec = *scheme + "@" + *listen
	}
	var err error
	if o.listeners, err = parseListeners(spec); err == nil {
		err = run(o)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "netflowprobe:", err)
		os.Exit(1)
	}
}

func parseListeners(spec string) ([]listener, error) {
	var out []listener
	for item := range strings.SplitSeq(spec, ",") {
		scheme, addr, ok := strings.Cut(item, "@")
		if !ok {
			return nil, fmt.Errorf("listener %q: want scheme@host:port", item)
		}
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		port, err := strconv.Atoi(portStr)
		if err != nil {
			return nil, err
		}
		out = append(out, listener{scheme, host, port})
	}
	return out, nil
}

func run(o options) error {
	f := mwnetflowreceiver.NewFactory()
	var ls []any
	for _, l := range o.listeners {
		ls = append(ls, map[string]any{"scheme": l.scheme, "hostname": l.host, "port": l.port, "enable_biflow_parsing": o.biflow})
	}
	cfg := f.CreateDefaultConfig()
	if err := confmap.NewFromStringMap(map[string]any{
		"namespace":                      o.namespace,
		"reverse_dns_enrichment_enabled": o.rdns,
		"listeners":                      ls,
		"aggregation": map[string]any{
			"flush_interval":               o.flush.String(),
			"max_flows_per_flush_interval": o.topN,
		},
	}).Unmarshal(cfg); err != nil {
		return err
	}

	logCfg := zap.NewProductionConfig()
	if o.debug {
		logCfg.Level = zap.NewAtomicLevelAt(zap.DebugLevel)
	}
	logger, err := logCfg.Build()
	if err != nil {
		return err
	}
	// The receiver's own counters, read back for -stats and the report.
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
	out := &output{endpoint: o.otlpEndpoint, client: &http.Client{Timeout: 30 * time.Second}}
	sink, err := consumer.NewLogs(func(_ context.Context, ld plog.Logs) error {
		out.records.Add(int64(ld.LogRecordCount()))
		out.flushes.Add(1)
		if perr := out.post(ld); perr != nil {
			fmt.Fprintln(os.Stderr, "netflowprobe: export:", perr)
		}
		if !o.quiet {
			report(ld, start, o.records, counters(reader)["flows_received"])
		}
		return nil
	})
	if err != nil {
		return err
	}
	r, err := f.CreateLogs(context.Background(), set, cfg, sink)
	if err != nil {
		return err
	}
	if serr := r.Start(context.Background(), nil); serr != nil {
		return serr
	}
	fmt.Printf("listening on %v, flush interval %s\n", o.listeners, o.flush)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if o.duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.duration)
		defer cancel()
	}
	if o.stats > 0 {
		go func() {
			t := time.NewTicker(o.stats)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					printStats(start, reader, out)
				}
			}
		}()
	}
	<-ctx.Done()
	stopAt := time.Now()
	fmt.Println("stopping: flushing every flow still held")
	err = r.Shutdown(context.Background())
	printStats(start, reader, out)
	fmt.Printf("shutdown took %s\n", time.Since(stopAt).Round(time.Millisecond))
	return err
}

// output posts each flush as an OTLP/HTTP request, gzip-compressed, the way the
// otlphttp exporter sends logs.
type output struct {
	endpoint string
	client   *http.Client

	records, flushes, requests, bytesOut, errors atomic.Int64
}

func (o *output) post(ld plog.Logs) error {
	if o.endpoint == "" || ld.LogRecordCount() == 0 {
		return nil
	}
	raw, err := plogotlp.NewExportRequestFromLogs(ld).MarshalProto()
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, werr := zw.Write(raw); werr != nil {
		return werr
	}
	if cerr := zw.Close(); cerr != nil {
		return cerr
	}
	o.bytesOut.Add(int64(buf.Len()))
	req, err := http.NewRequest(http.MethodPost, o.endpoint, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := o.client.Do(req)
	o.requests.Add(1)
	if err != nil {
		o.errors.Add(1)
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		o.errors.Add(1)
		return errors.New(resp.Status)
	}
	return nil
}

// counters reads the receiver's telemetry: counters and gauges by short name.
func counters(reader *sdkmetric.ManualReader) map[string]int64 {
	out := map[string]int64{}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		return out
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			name := strings.TrimPrefix(m.Name, "otelcol_receiver_mwnetflow_")
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range d.DataPoints {
					out[name] += dp.Value
				}
			case metricdata.Gauge[int64]:
				for _, dp := range d.DataPoints {
					out[name] = dp.Value
				}
			}
		}
	}
	return out
}

func printStats(start time.Time, reader *sdkmetric.ManualReader, out *output) {
	c := counters(reader)
	fmt.Printf("stats t=%.0fs received=%d flushed=%d records_out=%d flush_calls=%d contexts=%d buffer=%d packets_dropped=%d decode_errors=%d topn_dropped=%d export_requests=%d export_bytes=%d export_errors=%d\n",
		time.Since(start).Seconds(), c["flows_received"], c["flows_flushed"], out.records.Load(), out.flushes.Load(),
		c["flow_contexts"], c["buffer_length"], c["packets_dropped"], c["decode_errors"], c["flows_dropped"],
		out.requests.Load(), out.bytesOut.Load(), out.errors.Load())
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
