package profile

import (
	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmpreceiver/internal/profiledefinition"
)

// Metrics the Datadog agent adds to every profile, ported from
// pkg/collector/corechecks/snmp/internal/checkconfig (Apache-2.0):
// uptimeMetricConfig, always requested, and VPNTunnelMetrics, added when
// collect_vpn is on (buildprofile.go).

// uptimeMetric is snmp.sysUpTimeInstance: sysUpTime.0 in hundredths of a
// second, a gauge. The agent requests it for every device, whatever its
// profile.
var uptimeMetric = profiledefinition.MetricsConfig{
	Symbol: profiledefinition.SymbolConfig{OID: "1.3.6.1.2.1.1.3.0", Name: "sysUpTimeInstance"},
}

// vpnTunnelMetrics are the Cisco IPsec phase-2 tunnel counters
// (snmp.cipSecTun*), tagged by tunnel index and outside addresses. Unlike the
// agent, the addresses are formatted as IPs (198.51.100.34, not 0xc6336422),
// so the tags match the VPN tunnel records and the ndm_vpn_tunnel table.
var vpnTunnelMetrics = []profiledefinition.MetricsConfig{{
	MIB:   "CISCO-IPSEC-FLOW-MONITOR-MIB",
	Table: profiledefinition.SymbolConfig{OID: "1.3.6.1.4.1.9.9.171.1.3.2", Name: "cipSecTunnelTable"},
	Symbols: []profiledefinition.SymbolConfig{
		{OID: "1.3.6.1.4.1.9.9.171.1.3.2.1.10", Name: "cipSecTunActiveTime"},
		{OID: "1.3.6.1.4.1.9.9.171.1.3.2.1.27", Name: "cipSecTunHcInOctets"},
		{OID: "1.3.6.1.4.1.9.9.171.1.3.2.1.40", Name: "cipSecTunHcOutOctets"},
		{OID: "1.3.6.1.4.1.9.9.171.1.3.2.1.32", Name: "cipSecTunInPkts"},
		{OID: "1.3.6.1.4.1.9.9.171.1.3.2.1.45", Name: "cipSecTunOutPkts"},
		{OID: "1.3.6.1.4.1.9.9.171.1.3.2.1.36", Name: "cipSecTunInAuthFails"},
		{OID: "1.3.6.1.4.1.9.9.171.1.3.2.1.48", Name: "cipSecTunOutAuthFails"},
		{OID: "1.3.6.1.4.1.9.9.171.1.3.2.1.38", Name: "cipSecTunInDecryptFails"},
		{OID: "1.3.6.1.4.1.9.9.171.1.3.2.1.50", Name: "cipSecTunOutEncryptFails"},
	},
	MetricTags: profiledefinition.MetricTagConfigList{
		{Tag: "tunnel_index", Index: 1},
		{Tag: "local_outside_ip", Symbol: profiledefinition.SymbolConfig{OID: OIDCipSecTunLocalAddr, Name: "cipSecTunLocalAddr", Format: "ip_address"}},
		{Tag: "remote_outside_ip", Symbol: profiledefinition.SymbolConfig{OID: OIDCipSecTunRemoteAddr, Name: "cipSecTunRemoteAddr", Format: "ip_address"}},
	},
}}

// withDefaultMetrics returns def with the agent's default metrics, in the
// agent's order: uptime first (it is a requested metric, which comes before
// the profile's), the VPN tunnel table last. def itself is shared by every
// device using the profile, so it is copied, not changed.
func withDefaultMetrics(def *profiledefinition.ProfileDefinition, vpn bool) *profiledefinition.ProfileDefinition {
	out := *def
	out.Metrics = make([]profiledefinition.MetricsConfig, 0, len(def.Metrics)+1+len(vpnTunnelMetrics))
	out.Metrics = append(out.Metrics, uptimeMetric)
	out.Metrics = append(out.Metrics, def.Metrics...)
	if vpn {
		out.Metrics = append(out.Metrics, vpnTunnelMetrics...)
	}
	return &out
}
