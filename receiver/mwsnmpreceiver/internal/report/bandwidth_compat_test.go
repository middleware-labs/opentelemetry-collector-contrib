package report_test

import (
	"testing"
	"time"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/naming"
)

// Under Datadog names, interface utilisation is snmp.ifBandwidth{In,Out}Usage.rate
// in percent with the octet metric's tags, as the Datadog agent sends it
// (report_interface_volume_metrics.go), not hw.network.bandwidth.utilization.
func TestDatadogCompatBandwidthUsage(t *testing.T) {
	compiled := compileProfile(t, "_generic-if")
	opts := naming.DefaultOptions()
	opts.Scheme = naming.SchemeDatadogCompat
	b := newBuilder(t, opts)

	start := time.Now()
	md1 := poll(t, b, twoInterfaceDevice(0, 0), compiled, start)
	if _, ok := metricsByName(md1)["snmp.ifBandwidthInUsage.rate"]; ok {
		t.Error("usage cannot be derived from a single poll")
	}
	speed, ok := metricsByName(md1)["snmp.ifInSpeed"]
	if !ok {
		t.Fatal("snmp.ifInSpeed missing")
	}
	dp, found := findPoint(speed, map[string]string{"interface": "Gi0/1", "speed_source": "device"})
	if !found || dp.DoubleValue() != 10e9 {
		t.Fatalf("snmp.ifInSpeed for Gi0/1 = %v (found %v), want 1e10 bit/s with speed_source:device", dp.DoubleValue(), found)
	}
	if _, ok := metricsByName(md1)["snmp.ifOutSpeed"]; !ok {
		t.Error("snmp.ifOutSpeed missing")
	}

	// 10 Gbit/s; 1.25e9 bytes in 10s is 1 Gbit/s: 10%. Out: 2.5e8 bytes is 2%.
	md2 := poll(t, b, twoInterfaceDevice(1_250_000_000, 250_000_000), compiled, start.Add(10*time.Second))
	metrics := metricsByName(md2)
	if _, ok := metrics["hw.network.bandwidth.utilization"]; ok {
		t.Error("compat mode must not emit the semconv utilisation")
	}
	for name, want := range map[string]float64{"snmp.ifBandwidthInUsage.rate": 10, "snmp.ifBandwidthOutUsage.rate": 2} {
		m, ok := metrics[name]
		if !ok {
			t.Fatalf("%s not emitted on the second poll", name)
		}
		dp, found := findPoint(m, map[string]string{"interface": "Gi0/1", "interface_alias": "uplink-1"})
		if !found {
			t.Fatalf("%s has no point with the interface tags", name)
		}
		if got := dp.DoubleValue(); got < want-0.01 || got > want+0.01 {
			t.Errorf("%s = %v, want %v (percent)", name, got, want)
		}
	}
}

// As in the Datadog agent, a speed change starts over: no rate across it.
func TestDatadogCompatBandwidthSkipsSpeedChange(t *testing.T) {
	compiled := compileProfile(t, "_generic-if")
	opts := naming.DefaultOptions()
	opts.Scheme = naming.SchemeDatadogCompat
	b := newBuilder(t, opts)

	start := time.Now()
	poll(t, b, twoInterfaceDevice(0, 0), compiled, start)
	dev := twoInterfaceDevice(1_250_000_000, 0)
	dev.SetGauge(ifHighSpeedOID+".1", 1000)
	md := poll(t, b, dev, compiled, start.Add(10*time.Second))
	if m, ok := metricsByName(md)["snmp.ifBandwidthInUsage.rate"]; ok {
		if _, found := findPoint(m, map[string]string{"interface": "Gi0/1"}); found {
			t.Error("no usage may be derived across a speed change")
		}
	}
}

// The "both" scheme sends both names.
func TestBothSchemesBandwidthUsage(t *testing.T) {
	compiled := compileProfile(t, "_generic-if")
	opts := naming.DefaultOptions()
	opts.Scheme = naming.SchemeBoth
	b := newBuilder(t, opts)

	start := time.Now()
	poll(t, b, twoInterfaceDevice(0, 0), compiled, start)
	md := poll(t, b, twoInterfaceDevice(1_250_000_000, 0), compiled, start.Add(10*time.Second))
	metrics := metricsByName(md)
	for _, name := range []string{"hw.network.bandwidth.utilization", "snmp.ifBandwidthInUsage.rate"} {
		if _, ok := metrics[name]; !ok {
			t.Errorf("%s missing", name)
		}
	}
}
