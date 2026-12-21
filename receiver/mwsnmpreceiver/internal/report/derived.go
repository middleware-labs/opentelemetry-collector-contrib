package report

import (
	"strconv"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/naming"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/profiledefinition"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/snmp"
)

// IF-MIB OIDs needed to derive bandwidth utilisation.
const (
	oidIfHCInOctets  = "1.3.6.1.2.1.31.1.1.1.6"
	oidIfHCOutOctets = "1.3.6.1.2.1.31.1.1.1.10"
	oidIfInOctets    = "1.3.6.1.2.1.2.2.1.10"
	oidIfOutOctets   = "1.3.6.1.2.1.2.2.1.16"
	oidIfHighSpeed   = "1.3.6.1.2.1.31.1.1.1.15"
	oidIfSpeed       = "1.3.6.1.2.1.2.2.1.5"

	// utilizationMetric is a fraction, not a percentage: semconv gives
	// hw.network.bandwidth.utilization unit "1".
	utilizationMetric = "hw.network.bandwidth.utilization"

	// Datadog's derived interface metrics (report_interface_volume_metrics.go):
	// ifBandwidth{In,Out}Usage.rate is a percentage of ifHighSpeed, and
	// if{In,Out}Speed is the speed in bit/s with speed_source:device.
	ddBandwidthIn  = "ifBandwidthInUsage.rate"
	ddBandwidthOut = "ifBandwidthOutUsage.rate"
	ddInSpeed      = "ifInSpeed"
	ddOutSpeed     = "ifOutSpeed"
	ddIfHCInOctets = "ifHCInOctets"
)

// emitBandwidthUtilization derives interface utilisation from octet counter
// deltas against the interface's speed: hw.network.bandwidth.utilization (a
// fraction) under semconv names, and Datadog's snmp.ifBandwidth{In,Out}Usage.rate
// (a percentage) plus snmp.if{In,Out}Speed under Datadog names. With the "both"
// scheme, both are sent.
//
// This stays in the receiver, unlike other rates, because it needs a join
// between two tables (traffic counters and ifHighSpeed) that a metrics backend
// cannot easily express. Nothing is emitted on the first poll, since a delta
// needs two observations.
func (b *Builder) emitBandwidthUtilization(pool *metricPool, resolver *tagResolver,
	store *snmp.ValueStore, def *profiledefinition.ProfileDefinition, profileStatic map[string]string,
	ts pcommon.Timestamp, now time.Time,
) {
	// The octet counter's own resolution says which names are on: Names for
	// semconv, RawNames for Datadog's.
	probe := b.registry.Resolve("IF-MIB", profiledefinition.SymbolConfig{Name: ddIfHCInOctets})
	if len(probe.Names) > 0 {
		b.emitSemconvUtilization(pool, resolver, store, def, ts, now)
	}
	if len(probe.RawNames) > 0 {
		b.emitDatadogBandwidth(pool, resolver, store, def, profileStatic, ts, now)
	}
}

func (b *Builder) emitSemconvUtilization(pool *metricPool, resolver *tagResolver,
	store *snmp.ValueStore, def *profiledefinition.ProfileDefinition, ts pcommon.Timestamp, now time.Time,
) {
	speeds := interfaceSpeeds(store)
	if len(speeds) == 0 {
		return
	}

	directions := []struct {
		oids      []string
		direction string
	}{
		{[]string{oidIfHCInOctets, oidIfInOctets}, "receive"},
		{[]string{oidIfHCOutOctets, oidIfOutOctets}, "transmit"},
	}

	for _, dir := range directions {
		rows := firstAvailableColumn(store, dir.oids)
		for index, value := range rows {
			capacity, ok := speeds[index]
			if !ok || capacity <= 0 {
				continue
			}
			octets, err := value.Float()
			if err != nil {
				continue
			}

			fraction, ok := b.utilization(speedKey(dir.direction, index, capacity), octets, capacity, now)
			if !ok {
				continue
			}

			tags, _ := resolver.rowTags(interfaceNameTags(def), index)
			attrs := map[string]string{
				"hw.type":              "network",
				"network.io.direction": dir.direction,
				"hw.id":                "if_" + index,
			}
			if name := preferredName(tags); name != "" {
				attrs["hw.name"] = name
			}
			_ = pool.add(utilizationMetric, "1", naming.Gauge, attrs, fraction, ts, b, 0)
		}
	}
}

// emitDatadogBandwidth follows the Datadog agent exactly: only for profiles
// that collect ifHCInOctets / ifHCOutOctets, only against ifHighSpeed (no
// ifSpeed or 32-bit fallback), with the octet metric's own tags, a percentage,
// and no point when the speed changed since the last poll or the counter went
// backwards.
func (b *Builder) emitDatadogBandwidth(pool *metricPool, resolver *tagResolver,
	store *snmp.ValueStore, def *profiledefinition.ProfileDefinition, profileStatic map[string]string,
	ts pcommon.Timestamp, now time.Time,
) {
	highSpeeds, err := store.Column(oidIfHighSpeed)
	if err != nil || len(highSpeeds) == 0 {
		return
	}

	for i := range def.Metrics {
		m := &def.Metrics[i]
		if !m.IsColumn() {
			continue
		}
		static := mergeTags(nil, profileStatic, staticTags(m.StaticTags))
		for j := range m.Symbols {
			sym := &m.Symbols[j]
			var usage string
			switch sym.OID {
			case oidIfHCInOctets:
				usage = ddBandwidthIn
			case oidIfHCOutOctets:
				usage = ddBandwidthOut
			default:
				continue
			}
			rows, err := store.Column(sym.OID)
			if err != nil {
				continue
			}
			for _, index := range sortedKeys(rows) {
				mbits, err := highSpeeds[index].Float()
				if err != nil || mbits <= 0 {
					continue
				}
				bits := mbits * 1e6
				tags, _ := resolver.rowTags(m.MetricTags, index)
				attrs := mergeTags(nil, static, tags)

				if usage == ddBandwidthIn {
					// Datadog sends the speeds alongside ifHCInOctets only, once per row.
					speedAttrs := mergeTags(nil, map[string]string{"speed_source": "device"}, attrs)
					b.emitDatadogPoint(pool, m.MIB, ddInSpeed, speedAttrs, bits, ts)
					b.emitDatadogPoint(pool, m.MIB, ddOutSpeed, speedAttrs, bits, ts)
				}

				octets, err := rows[index].Float()
				if err != nil {
					continue
				}
				fraction, ok := b.utilization(speedKey(usage, index, bits/8), octets, bits/8, now)
				if !ok {
					continue
				}
				b.emitDatadogPoint(pool, m.MIB, usage, attrs, fraction*100, ts)
			}
		}
	}
}

// emitDatadogPoint emits a derived gauge under its Datadog name (snmp.<name>).
func (b *Builder) emitDatadogPoint(pool *metricPool, mib, name string, attrs map[string]string,
	value float64, ts pcommon.Timestamp,
) {
	for _, metric := range b.registry.Resolve(mib, profiledefinition.SymbolConfig{Name: name}).RawNames {
		raw := naming.Entry{Scale: 1, Metric: metric}
		_ = pool.add(metric, "", naming.Gauge, buildAttributes(raw, attrs, metric, "", "", name), value, ts, b, 0)
	}
}

// speedKey identifies a utilisation series, including the speed: as in the
// Datadog agent, a speed change starts a new series, so no rate is derived
// across it.
func speedKey(series, index string, capacity float64) string {
	return series + "|" + index + "|" + strconv.FormatFloat(capacity, 'f', -1, 64)
}

// utilization computes the fraction of capacity used since the previous poll,
// recording this poll's reading for next time.
func (b *Builder) utilization(key string, octets, capacityBytesPerSecond float64, now time.Time) (float64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	h := hashKey(key)
	previous, seen := b.prevCounters[h]
	b.prevCounters[h] = counterSample{value: octets, at: now, seen: b.generation}
	if !seen {
		return 0, false
	}

	elapsed := now.Sub(previous.at).Seconds()
	if elapsed <= 0 {
		return 0, false
	}
	// A counter that went backwards means the device reset or the counter
	// wrapped; deriving a rate from that would produce a nonsense spike.
	if octets < previous.value {
		return 0, false
	}

	bytesPerSecond := (octets - previous.value) / elapsed
	fraction := bytesPerSecond / capacityBytesPerSecond
	if fraction < 0 {
		return 0, false
	}
	return fraction, true
}

// interfaceSpeeds returns each interface's capacity in bytes per second,
// preferring ifHighSpeed because ifSpeed saturates at 4.29 Gbit/s.
func interfaceSpeeds(store *snmp.ValueStore) map[string]float64 {
	out := map[string]float64{}

	if rows, err := store.Column(oidIfSpeed); err == nil {
		for index, value := range rows {
			if bits, err := value.Float(); err == nil && bits > 0 {
				out[index] = bits / 8
			}
		}
	}
	// ifHighSpeed is in Mbit/s and overwrites the ifSpeed estimate.
	if rows, err := store.Column(oidIfHighSpeed); err == nil {
		for index, value := range rows {
			if mbits, err := value.Float(); err == nil && mbits > 0 {
				out[index] = mbits * 125000
			}
		}
	}
	return out
}

// firstAvailableColumn returns the first of several equivalent columns that the
// device actually answered, so a 64-bit counter is preferred over its 32-bit
// counterpart.
func firstAvailableColumn(store *snmp.ValueStore, oids []string) map[string]snmp.ResultValue {
	for _, oid := range oids {
		if rows, err := store.Column(oid); err == nil && len(rows) > 0 {
			return rows
		}
	}
	return nil
}

// interfaceNameTags finds the profile's interface-naming tags, so a derived
// metric carries the same hw.name as the collected ones.
func interfaceNameTags(def *profiledefinition.ProfileDefinition) profiledefinition.MetricTagConfigList {
	for _, m := range def.Metrics {
		if m.Table.OID != "1.3.6.1.2.1.2.2" {
			continue
		}
		for _, tag := range m.MetricTags {
			if tag.Tag == "interface" {
				return profiledefinition.MetricTagConfigList{tag}
			}
		}
	}
	return nil
}
