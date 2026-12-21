package report

import (
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
)

// Device reachability gauges, as the Datadog agent sends them on every check
// (devicecheck.go): 1 and 0 when the device answered, 0 and 1 when it did not.
// They are what a "device down" monitor watches, so they are sent on failed
// polls too, with the device's last known resource.
const (
	MetricDeviceReachable   = "snmp.device.reachable"
	MetricDeviceUnreachable = "snmp.device.unreachable"
)

// AppendReachability adds the two reachability gauges to the first resource of
// md, the device's, creating it with the given resource attributes when md is
// empty (a failed poll).
func AppendReachability(md pmetric.Metrics, resource pcommon.Map, reachable bool, now time.Time) {
	var sm pmetric.ScopeMetrics
	if md.ResourceMetrics().Len() == 0 {
		rm := md.ResourceMetrics().AppendEmpty()
		resource.CopyTo(rm.Resource().Attributes())
		sm = rm.ScopeMetrics().AppendEmpty()
		sm.Scope().SetName(ScopeName)
	} else {
		rm := md.ResourceMetrics().At(0)
		if rm.ScopeMetrics().Len() == 0 {
			rm.ScopeMetrics().AppendEmpty().Scope().SetName(ScopeName)
		}
		sm = rm.ScopeMetrics().At(0)
	}

	ts := pcommon.NewTimestampFromTime(now)
	up, down := 0.0, 1.0
	if reachable {
		up, down = 1, 0
	}
	for _, g := range []struct {
		name  string
		value float64
		desc  string
	}{
		{MetricDeviceReachable, up, "1 when the device answered the last poll, else 0."},
		{MetricDeviceUnreachable, down, "1 when the device did not answer the last poll, else 0."},
	} {
		m := sm.Metrics().AppendEmpty()
		m.SetName(g.name)
		m.SetDescription(g.desc)
		dp := m.SetEmptyGauge().DataPoints().AppendEmpty()
		dp.SetTimestamp(ts)
		dp.SetDoubleValue(g.value)
	}
}
