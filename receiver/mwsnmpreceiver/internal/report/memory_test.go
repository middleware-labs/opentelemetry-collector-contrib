package report_test

import (
	"math"
	"testing"
	"time"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/naming"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/snmptest"
)

const (
	ciscoMemPoolUsed = "1.3.6.1.4.1.9.9.48.1.1.1.5"
	ciscoMemPoolFree = "1.3.6.1.4.1.9.9.48.1.1.1.6"
	hrStorageSize    = "1.3.6.1.2.1.25.2.3.1.5"
	hrStorageUsed    = "1.3.6.1.2.1.25.2.3.1.6"
	fortiMemUsage    = "1.3.6.1.4.1.12356.101.4.1.4.0"
)

func memoryValues(t *testing.T, scheme naming.Scheme, profileName string, dev *snmptest.Fake, metric string) []float64 {
	t.Helper()
	opts := naming.DefaultOptions()
	opts.Scheme = scheme
	b := newBuilder(t, opts)
	md := poll(t, b, dev, compileProfile(t, profileName), time.Now())
	m, ok := metricsByName(md)[metric]
	if !ok {
		return nil
	}
	points := dataPoints(m)
	out := make([]float64, 0, points.Len())
	for i := 0; i < points.Len(); i++ {
		out = append(out, points.At(i).DoubleValue())
	}
	return out
}

func assertValues(t *testing.T, got, want []float64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if math.Abs(got[i]-want[i]) > 1e-9 {
			t.Errorf("point %d = %v, want %v", i, got[i], want[i])
		}
	}
}

// Cisco reports bytes used and free per memory pool: the usage percent is
// derived per pool, as the Datadog agent does.
func TestMemoryUsageFromUsedAndFree(t *testing.T) {
	dev := func() *snmptest.Fake {
		d := snmptest.New()
		d.SetGauge(ciscoMemPoolUsed+".1", 300)
		d.SetGauge(ciscoMemPoolFree+".1", 700)
		d.SetGauge(ciscoMemPoolUsed+".2", 50)
		d.SetGauge(ciscoMemPoolFree+".2", 50)
		return d
	}
	assertValues(t, memoryValues(t, naming.SchemeDatadogCompat, "_cisco-cpu-memory", dev(), "snmp.memory.usage"),
		[]float64{30, 50})
	assertValues(t, memoryValues(t, naming.SchemeSemconv, "_cisco-cpu-memory", dev(), "system.memory.utilization"),
		[]float64{0.3, 0.5})
}

// HOST-RESOURCES reports used and total storage units.
func TestMemoryUsageFromUsedAndTotal(t *testing.T) {
	d := snmptest.New()
	d.SetInt(hrStorageSize+".1", 200)
	d.SetInt(hrStorageUsed+".1", 50)
	d.SetInt(hrStorageSize+".2", 0) // a zero total is skipped, not a division by zero
	d.SetInt(hrStorageUsed+".2", 0)
	assertValues(t, memoryValues(t, naming.SchemeDatadogCompat, "_generic-host-cpu-memory", d, "snmp.memory.usage"),
		[]float64{25})
}

// A device that already reports the percent gets nothing extra.
func TestMemoryUsageNotDerivedWhenReported(t *testing.T) {
	d := snmptest.New()
	d.SetGauge(fortiMemUsage, 42)
	got := memoryValues(t, naming.SchemeDatadogCompat, "_fortinet-fortigate-cpu-memory", d, "snmp.memory.usage")
	if len(got) != 1 {
		t.Fatalf("got %d points, want only the reported one", len(got))
	}
}

// When two tables define memory.used and memory.free, the last one wins, as in
// the Datadog agent. The Nexus profile's own cempMemPoolTable comes before the
// generic ciscoMemoryPoolTable it extends, so the generic pools are reported:
// on the lab Nexus, Datadog shows mem:1 and mem:2 from ciscoMemoryPoolTable.
func TestMemoryUsageLastTableWins(t *testing.T) {
	const (
		cempUsed = "1.3.6.1.4.1.9.9.221.1.1.1.1.18"
		cempFree = "1.3.6.1.4.1.9.9.221.1.1.1.1.20"
	)
	d := snmptest.New()
	d.SetGauge(cempUsed+".22.1", 900)
	d.SetGauge(cempFree+".22.1", 100)
	d.SetGauge(ciscoMemPoolUsed+".1", 300)
	d.SetGauge(ciscoMemPoolFree+".1", 700)
	d.SetGauge(ciscoMemPoolUsed+".2", 50)
	d.SetGauge(ciscoMemPoolFree+".2", 50)
	assertValues(t, memoryValues(t, naming.SchemeDatadogCompat, "cisco-nexus", d, "snmp.memory.usage"),
		[]float64{30, 50})
}
