package report

import (
	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/naming"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/profiledefinition"
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/snmp"
)

// Symbol names the profiles map every vendor's memory OIDs onto.
const (
	memUsage = "memory.usage"
	memUsed  = "memory.used"
	memFree  = "memory.free"
	memTotal = "memory.total"
)

// memSample is one memory reading with the attributes its datapoint carries.
type memSample struct {
	value float64
	attrs map[string]string
	mib   string
}

// memSamples holds a poll's memory readings: scalars by symbol name, table rows
// by symbol name and row index.
type memSamples struct {
	scalar map[string]memSample
	column map[string]map[string]memSample
}

// emitMemoryUsage derives memory.usage, a percent, when the profile gives only
// used, free or total, as the Datadog agent does (report_memory_usage.go).
// Most vendors report bytes used and free, not a percentage, so without this a
// device's memory utilization would be missing.
//
// Same rules as the agent: scalars win over table rows; nothing is derived when
// the profile already has memory.usage; the first of used/total, used/free and
// total/free that is available is used; a derived point carries the tags of the
// used reading (of total for total/free).
func (b *Builder) emitMemoryUsage(pool *metricPool, resolver *tagResolver, store *snmp.ValueStore,
	def *profiledefinition.ProfileDefinition, profileStatic map[string]string, ts pcommon.Timestamp,
) {
	samples := collectMemorySamples(resolver, store, def, profileStatic)
	if len(samples.scalar) > 0 {
		if s, ok := deriveMemoryUsage(samples.scalar); ok {
			b.emitMemoryPoint(pool, s, ts)
		}
		return
	}
	if _, ok := samples.column[memUsage]; ok {
		return
	}
	for _, s := range deriveColumnMemoryUsage(samples.column) {
		b.emitMemoryPoint(pool, s, ts)
	}
}

// collectMemorySamples reads the profile's memory symbols, with the profile's
// own scale_factor applied. When several metrics define the same name, the
// last one that has a value wins, as in the Datadog agent (report_metrics.go
// overwrites scalarSamples and columnSamples per metric). The merged profile
// lists its own metrics first and the extended profiles' after, so a vendor
// profile's table loses to a generic one that defines the same symbol, which
// is what Datadog reports (on a Nexus, ciscoMemoryPoolTable, not
// cempMemPoolTable).
func collectMemorySamples(resolver *tagResolver, store *snmp.ValueStore,
	def *profiledefinition.ProfileDefinition, profileStatic map[string]string,
) memSamples {
	out := memSamples{scalar: map[string]memSample{}, column: map[string]map[string]memSample{}}
	raw := naming.Entry{Scale: 1}

	for i := range def.Metrics {
		m := &def.Metrics[i]
		static := mergeTags(nil, profileStatic, staticTags(m.StaticTags))

		if !m.IsColumn() {
			name := m.Symbol.Name
			if !isMemorySymbol(name) {
				continue
			}
			value, err := store.Scalar(m.Symbol.OID)
			if err != nil {
				continue
			}
			number, err := floatValue(m.Symbol, value, raw.Scale)
			if err != nil {
				continue
			}
			tags, _ := resolver.deviceTags(m.MetricTags)
			out.scalar[name] = memSample{value: number, attrs: mergeTags(nil, static, tags), mib: m.MIB}
			continue
		}

		for j := range m.Symbols {
			sym := &m.Symbols[j]
			if !isMemorySymbol(sym.Name) || sym.OID == "" {
				continue
			}
			rows, err := store.Column(sym.OID)
			if err != nil || len(rows) == 0 {
				continue
			}
			byIndex := make(map[string]memSample, len(rows))
			for index, value := range rows {
				number, err := floatValue(*sym, value, raw.Scale)
				if err != nil {
					continue
				}
				tags, _ := resolver.rowTags(m.MetricTags, index)
				byIndex[index] = memSample{value: number, attrs: mergeTags(nil, static, tags), mib: m.MIB}
			}
			if len(byIndex) > 0 {
				out.column[sym.Name] = byIndex
			}
		}
	}
	return out
}

// deriveMemoryUsage computes the scalar memory.usage.
func deriveMemoryUsage(s map[string]memSample) (memSample, bool) {
	if _, ok := s[memUsage]; ok {
		return memSample{}, false
	}
	used, hasUsed := s[memUsed]
	total, hasTotal := s[memTotal]
	free, hasFree := s[memFree]
	switch {
	case hasUsed && hasTotal:
		return withUsage(used, used.value, total.value)
	case hasUsed && hasFree:
		return withUsage(used, used.value, used.value+free.value)
	case hasTotal && hasFree:
		return withUsage(total, total.value-free.value, total.value)
	}
	return memSample{}, false
}

// deriveColumnMemoryUsage computes memory.usage per row. As in the agent, one
// pair is chosen for the whole table: used/total, else used/free, else
// total/free.
func deriveColumnMemoryUsage(c map[string]map[string]memSample) []memSample {
	used, hasUsed := c[memUsed]
	total, hasTotal := c[memTotal]
	free, hasFree := c[memFree]

	var out []memSample
	add := func(base memSample, usedValue, totalValue float64) {
		if s, ok := withUsage(base, usedValue, totalValue); ok {
			out = append(out, s)
		}
	}
	switch {
	case hasUsed && hasTotal:
		for _, index := range sortedKeys(used) {
			if t, ok := total[index]; ok {
				add(used[index], used[index].value, t.value)
			}
		}
	case hasUsed && hasFree:
		for _, index := range sortedKeys(used) {
			if f, ok := free[index]; ok {
				add(used[index], used[index].value, used[index].value+f.value)
			}
		}
	case hasTotal && hasFree:
		for _, index := range sortedKeys(total) {
			if f, ok := free[index]; ok {
				add(total[index], total[index].value-f.value, total[index].value)
			}
		}
	}
	return out
}

// withUsage returns base carrying used/total as a percent. Like the agent, it
// refuses a zero total or a negative used value.
func withUsage(base memSample, used, total float64) (memSample, bool) {
	if total == 0 || used < 0 {
		return memSample{}, false
	}
	base.value = used / total * 100
	return base, true
}

// emitMemoryPoint emits a derived memory.usage reading under the configured
// naming scheme, exactly as a collected memory.usage symbol would be: the
// Datadog name (snmp.memory.usage) carries the percent, the semconv name
// (system.memory.utilization) gets the registry's scale to a fraction.
func (b *Builder) emitMemoryPoint(pool *metricPool, s memSample, ts pcommon.Timestamp) {
	resolution := b.registry.Resolve(s.mib, profiledefinition.SymbolConfig{Name: memUsage})

	for _, name := range resolution.RawNames {
		raw := naming.Entry{Scale: 1, Metric: name}
		_ = pool.add(name, "", naming.Gauge, buildAttributes(raw, s.attrs, name, "", "", memUsage), s.value, ts, b, 0)
	}

	entry := resolution.Entry
	scale := entry.Scale
	if scale == 0 {
		scale = 1
	}
	instrument := entry.Instrument
	if resolution.Generated {
		instrument = naming.Gauge
	}
	for _, name := range resolution.Names {
		_ = pool.add(name, entry.Unit, instrument, buildAttributes(entry, s.attrs, name, "", "", memUsage),
			s.value*scale, ts, b, entry.Priority)
	}
}

func isMemorySymbol(name string) bool {
	switch name {
	case memUsage, memUsed, memFree, memTotal:
		return true
	}
	return false
}
