// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwnetflowreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver"

import (
	"net/netip"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"
)

// eventName marks a log record as one merged flow.
const eventName = "network.flow"

// Attribute keys. The source, destination and network keys are semantic
// conventions; the flow.* keys follow the upstream netflowreceiver where it has
// one, so the two receivers' records look alike.
const (
	attrSourceAddress      = "source.address"
	attrSourcePort         = "source.port"
	attrDestinationAddress = "destination.address"
	attrDestinationPort    = "destination.port"
	attrNetworkTransport   = "network.transport"
	attrNetworkType        = "network.type"

	attrBytes        = "flow.io.bytes"
	attrPackets      = "flow.io.packets"
	attrSamplingRate = "flow.sampling_rate"
	attrType         = "flow.type"
	attrStart        = "flow.start"
	attrEnd          = "flow.end"
	attrSequenceNum  = "flow.sequence_num"
	attrIPProtocol   = "flow.ip_protocol"
	attrTCPFlags     = "flow.tcp_flags"
	attrIPTos        = "flow.ip_tos"
	attrDSCP         = "flow.dscp"
	attrDSCPName     = "flow.dscp_name"
	attrInIf         = "flow.in_if"
	attrOutIf        = "flow.out_if"
	attrSrcMask      = "flow.src_mask"
	attrDstMask      = "flow.dst_mask"
	attrNextHop      = "flow.next_hop"
	attrDirection    = "flow.direction"

	// MAC addresses, under the Datadog agent's field names. Only set when
	// the record has one: NetFlow v9 / IPFIX fields 56, 57, 80, 81, or the
	// sampled Ethernet header for sFlow.
	attrSourceMAC      = "source.mac"
	attrDestinationMAC = "destination.mac"

	// Reverse DNS names of private addresses, under the Datadog agent's
	// field names (source.reverse_dns_hostname in its payload).
	attrSourceHostname      = "source.reverse_dns_hostname"
	attrDestinationHostname = "destination.reverse_dns_hostname"

	attrExporterAddress = "flow.exporter.address"
	attrNamespace       = "flow.namespace"
	// attrDeviceID is the exporter's device ID, <namespace>:<exporter ip>: the
	// host.id the mwsnmp receiver gives the same device, so the backend can
	// look up its name, and its interfaces by flow.in_if / flow.out_if.
	attrDeviceID = "flow.device.id"
)

// buildLogs turns the flows of one flush into log records, one per flow.
//
// Values are formatted as in the Datadog agent's payload, except masks and TCP
// flags: ports are strings ("*" when rolled up), start and end are Unix
// seconds and flow.type is netflow5, netflow9, ipfix or sflow5. Masks are the
// prefix length (16) and TCP flags the flags byte (0x12 for SYN and ACK), so
// the backend can store both as UInt8; it builds the prefix from the address
// and the mask when queried.
//
// An address that is missing is left out, never sent as "": the backend stores
// addresses as IPv6, and an empty string fails the whole insert.
//
// Counts are the sampled counts: flow.io.bytes is not multiplied by
// flow.sampling_rate (0 when the exporter did not announce one). The backend
// multiplies, as Datadog's does.
//
// The timestamp is the flush time: the record covers the traffic of the flow
// key since its previous flush, from flow.start to flow.end.
//
// hostname returns the reverse DNS name of an address, or "" (it is only set
// when reverse DNS enrichment is on).
func buildLogs(flushTime time.Time, flows []*flowagg.Flow, hostname func(netip.Addr) string) plog.Logs {
	logs := plog.NewLogs()
	sl := logs.ResourceLogs().AppendEmpty().ScopeLogs().AppendEmpty()
	sl.Scope().SetName(scopeName)
	records := sl.LogRecords()
	records.EnsureCapacity(len(flows))

	ts := pcommon.NewTimestampFromTime(flushTime)
	for _, f := range flows {
		r := records.AppendEmpty()
		r.SetEventName(eventName)
		r.SetTimestamp(ts)
		r.SetObservedTimestamp(ts)

		a := r.Attributes()
		a.EnsureCapacity(24)
		putAddr(a, attrSourceAddress, f.SrcAddr)
		a.PutStr(attrSourcePort, portString(f.SrcPort))
		putAddr(a, attrDestinationAddress, f.DstAddr)
		a.PutStr(attrDestinationPort, portString(f.DstPort))
		a.PutStr(attrNetworkTransport, getTransportName(f.IPProtocol))
		a.PutStr(attrNetworkType, getEtypeName(f.EtherType))

		a.PutInt(attrBytes, int64(f.Bytes))
		a.PutInt(attrPackets, int64(f.Packets))
		a.PutInt(attrSamplingRate, int64(f.SamplingRate))
		a.PutStr(attrType, f.Type)
		a.PutStr(attrDirection, directionName(f.Direction))
		a.PutInt(attrStart, int64(f.StartNs/uint64(time.Second)))
		a.PutInt(attrEnd, int64(f.EndNs/uint64(time.Second)))
		a.PutInt(attrSequenceNum, int64(f.SequenceNum))
		a.PutInt(attrIPProtocol, int64(f.IPProtocol))
		a.PutInt(attrTCPFlags, int64(f.TCPFlags&0xff))
		a.PutInt(attrIPTos, int64(f.Tos))
		a.PutInt(attrDSCP, int64(f.Tos>>2))
		a.PutStr(attrDSCPName, dscpName(f.Tos))
		a.PutInt(attrInIf, int64(f.InputInterface))
		a.PutInt(attrOutIf, int64(f.OutputInterface))
		a.PutInt(attrSrcMask, int64(f.SrcMask))
		a.PutInt(attrDstMask, int64(f.DstMask))
		if f.NextHop.IsValid() && !f.NextHop.IsUnspecified() {
			a.PutStr(attrNextHop, f.NextHop.String())
		}
		if f.SrcMac != 0 {
			a.PutStr(attrSourceMAC, macString(f.SrcMac))
		}
		if f.DstMac != 0 {
			a.PutStr(attrDestinationMAC, macString(f.DstMac))
		}

		if hostname != nil {
			if h := hostname(f.SrcAddr); h != "" {
				a.PutStr(attrSourceHostname, h)
			}
			if h := hostname(f.DstAddr); h != "" {
				a.PutStr(attrDestinationHostname, h)
			}
		}

		// Mapped fields; validation keeps them off the receiver's own names.
		for k, v := range f.Extra {
			switch v := v.(type) {
			case int64:
				a.PutInt(k, v)
			case string:
				a.PutStr(k, v)
			}
		}

		exporter := addrString(f.Exporter)
		putAddr(a, attrExporterAddress, f.Exporter)
		a.PutStr(attrNamespace, f.Namespace)
		a.PutStr(attrDeviceID, f.Namespace+":"+exporter)
	}
	return logs
}

// directionName maps field 61's values as the Datadog agent does: 1 is
// egress, anything else ingress.
func directionName(d uint32) string {
	if d == flowagg.DirectionEgress {
		return "egress"
	}
	return "ingress"
}

// macString formats the low 48 bits as aa:bb:cc:dd:ee:ff, as the Datadog
// agent does (comp/netflow/format.MacAddress).
func macString(v uint64) string {
	const hexDigits = "0123456789abcdef"
	b := make([]byte, 0, 17)
	for shift := 40; shift >= 0; shift -= 8 {
		if shift != 40 {
			b = append(b, ':')
		}
		o := byte(v >> uint(shift))
		b = append(b, hexDigits[o>>4], hexDigits[o&0xf])
	}
	return string(b)
}

// putAddr sets key to the address, or leaves it out when there is none.
func putAddr(attrs pcommon.Map, key string, a netip.Addr) {
	if a.IsValid() {
		attrs.PutStr(key, a.String())
	}
}

func addrString(a netip.Addr) string {
	if !a.IsValid() {
		return ""
	}
	return a.String()
}
