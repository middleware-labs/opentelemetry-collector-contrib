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
	attrInIf         = "flow.in_if"
	attrOutIf        = "flow.out_if"
	attrSrcMask      = "flow.src_mask"
	attrDstMask      = "flow.dst_mask"
	attrNextHop      = "flow.next_hop"

	attrExporterAddress = "flow.exporter.address"
	attrNamespace       = "flow.namespace"
	// attrDeviceID is the exporter's device ID, <namespace>:<exporter ip>: the
	// host.id the mwsnmp receiver gives the same device, so the backend can
	// look up its name, and its interfaces by flow.in_if / flow.out_if.
	attrDeviceID = "flow.device.id"
)

// buildLogs turns the flows of one flush into log records, one per flow.
//
// Counts are the sampled counts: flow.io.bytes is not multiplied by
// flow.sampling_rate (0 when the exporter did not announce one). The backend
// multiplies, as Datadog's does.
//
// The timestamp is the flush time: the record covers the traffic of the flow
// key since its previous flush, from flow.start to flow.end.
func buildLogs(flushTime time.Time, flows []*flowagg.Flow) plog.Logs {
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
		a.PutStr(attrSourceAddress, addrString(f.SrcAddr))
		a.PutInt(attrSourcePort, int64(f.SrcPort))
		a.PutStr(attrDestinationAddress, addrString(f.DstAddr))
		a.PutInt(attrDestinationPort, int64(f.DstPort))
		a.PutStr(attrNetworkTransport, getTransportName(f.IPProtocol))
		a.PutStr(attrNetworkType, getEtypeName(f.EtherType))

		a.PutInt(attrBytes, int64(f.Bytes))
		a.PutInt(attrPackets, int64(f.Packets))
		a.PutInt(attrSamplingRate, int64(f.SamplingRate))
		a.PutStr(attrType, f.Type)
		a.PutInt(attrStart, int64(f.StartNs))
		a.PutInt(attrEnd, int64(f.EndNs))
		a.PutInt(attrSequenceNum, int64(f.SequenceNum))
		a.PutInt(attrIPProtocol, int64(f.IPProtocol))
		a.PutInt(attrTCPFlags, int64(f.TCPFlags))
		a.PutInt(attrIPTos, int64(f.Tos))
		a.PutInt(attrInIf, int64(f.InputInterface))
		a.PutInt(attrOutIf, int64(f.OutputInterface))
		a.PutInt(attrSrcMask, int64(f.SrcMask))
		a.PutInt(attrDstMask, int64(f.DstMask))
		if f.NextHop.IsValid() && !f.NextHop.IsUnspecified() {
			a.PutStr(attrNextHop, f.NextHop.String())
		}

		exporter := addrString(f.Exporter)
		a.PutStr(attrExporterAddress, exporter)
		a.PutStr(attrNamespace, f.Namespace)
		a.PutStr(attrDeviceID, f.Namespace+":"+exporter)
	}
	return logs
}

func addrString(a netip.Addr) string {
	if !a.IsValid() {
		return ""
	}
	return a.String()
}
