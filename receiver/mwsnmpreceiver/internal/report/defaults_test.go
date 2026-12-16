package report_test

import (
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
	"go.opentelemetry.io/collector/pdata/pmetric"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/naming"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/profile"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/snmptest"
)

func compileProfileWith(t *testing.T, name string, opts profile.CompileOptions) *profile.Compiled {
	t.Helper()
	store, err := profile.NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	def, err := store.Resolve(name)
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := profile.CompileWith(def, opts)
	if err != nil {
		t.Fatal(err)
	}
	return compiled
}

// Every device reports snmp.sysUpTimeInstance, whatever its profile, as the
// Datadog agent does: the raw sysUpTime.0 in hundredths of a second.
func TestUptimeForEveryProfile(t *testing.T) {
	for _, name := range []string{"cisco-nexus", "palo-alto", "meraki", "generic-device"} {
		t.Run(name, func(t *testing.T) {
			d := snmptest.New()
			d.Set("1.3.6.1.2.1.1.3.0", gosnmp.SnmpPDU{Type: gosnmp.TimeTicks, Value: uint32(1210279753)})
			opts := naming.DefaultOptions()
			opts.Scheme = naming.SchemeDatadogCompat
			b := newBuilder(t, opts)
			md := poll(t, b, d, compileProfileWith(t, name, profile.CompileOptions{}), time.Now())
			m, ok := metricsByName(md)["snmp.sysUpTimeInstance"]
			if !ok {
				t.Fatal("snmp.sysUpTimeInstance missing")
			}
			if m.Type() != pmetric.MetricTypeGauge {
				t.Errorf("type %v, want a gauge as in Datadog", m.Type())
			}
			points := dataPoints(m)
			if points.Len() != 1 || points.At(0).DoubleValue() != 1210279753 {
				t.Fatalf("got %d points, first %v; want one point of 1210279753", points.Len(), points.At(0).DoubleValue())
			}
		})
	}
}

// With VPN collection on, a Cisco router reports the IPsec tunnel counters
// (snmp.cipSecTun*) tagged like Datadog's, tunnel_index and the outside
// addresses, except that the addresses are IPs, not Datadog's 0x hex.
func TestCiscoIPsecTunnelMetrics(t *testing.T) {
	const table = "1.3.6.1.4.1.9.9.171.1.3.2.1."
	dev := func(pkts uint64) *snmptest.Fake {
		d := snmptest.New()
		d.SetBytes(table+"4.1", []byte{0xc6, 0x33, 0x64, 0x22})
		d.SetBytes(table+"5.1", []byte{0xc6, 0x33, 0x64, 0x32})
		d.SetCounter32(table+"32.1", uint(pkts))
		return d
	}
	opts := naming.DefaultOptions()
	opts.Scheme = naming.SchemeDatadogCompat
	b := newBuilder(t, opts)

	withVPN := compileProfileWith(t, "cisco_isr_4431", profile.CompileOptions{VPN: true})
	start := time.Now()
	poll(t, b, dev(100), withVPN, start)
	md := poll(t, b, dev(160), withVPN, start.Add(time.Minute))
	m, ok := metricsByName(md)["snmp.cipSecTunInPkts"]
	if !ok {
		t.Fatal("snmp.cipSecTunInPkts missing")
	}
	attrs := dataPoints(m).At(0).Attributes().AsRaw()
	want := map[string]any{"tunnel_index": "1", "local_outside_ip": "198.51.100.34", "remote_outside_ip": "198.51.100.50"}
	for k, v := range want {
		if attrs[k] != v {
			t.Errorf("%s = %v, want %v (all: %v)", k, attrs[k], v, attrs)
		}
	}

	without := compileProfileWith(t, "cisco_isr_4431", profile.CompileOptions{})
	md = poll(t, newBuilder(t, opts), dev(100), without, start)
	if _, ok := metricsByName(md)["snmp.cipSecTunInPkts"]; ok {
		t.Error("IPsec metrics collected with VPN collection off")
	}
}
