// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Portions of this package are adapted from the Datadog Agent
// (github.com/DataDog/datadog-agent, comp/netflow), licensed under the Apache
// License Version 2.0. Copyright 2022-present Datadog, Inc. See NOTICE.

// Package flowagg merges flow records over a time window before they are sent,
// the way the Datadog agent's NetFlow aggregator does: one record per flow key
// per flush interval, with ephemeral ports rolled up and an optional top-N.
package flowagg // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"

import "net/netip"

// EphemeralPort is the port of a flow side whose ports were rolled up: the
// side used too many different ports with one peer to keep them apart.
const EphemeralPort int32 = -1

// Flow directions, as NetFlow v9 / IPFIX field 61 (flowDirection) encodes
// them. Records without the field (NetFlow v5, sFlow) are ingress, as in the
// Datadog agent.
const (
	DirectionIngress uint32 = 0
	DirectionEgress  uint32 = 1
)

// Flow is one flow record, as decoded or as merged over a window.
type Flow struct {
	Namespace    string
	Type         string // netflow5, netflow9, ipfix, sflow5
	SequenceNum  uint32
	SamplingRate uint64
	Direction    uint32 // DirectionIngress or DirectionEgress

	Exporter netip.Addr

	// Flow times in Unix nanoseconds: the earliest start and the latest end of
	// the merged records.
	StartNs uint64
	EndNs   uint64

	// Sampled counts, not multiplied by SamplingRate.
	Bytes   uint64
	Packets uint64

	SrcAddr netip.Addr
	DstAddr netip.Addr
	SrcPort int32 // EphemeralPort when rolled up
	DstPort int32 // EphemeralPort when rolled up

	EtherType  uint32
	IPProtocol uint32
	TCPFlags   uint32 // OR of the merged records
	Tos        uint32

	InputInterface  uint32
	OutputInterface uint32

	SrcMask uint32
	DstMask uint32
	NextHop netip.Addr

	// MAC addresses in the low 48 bits; 0 when the record has none (NetFlow
	// v5 never does). Not part of the key: a merged flow keeps the first
	// record's MACs, as in the Datadog agent.
	SrcMac uint64
	DstMac uint64

	// Extra holds the values of mapped NetFlow v9 / IPFIX fields, by
	// attribute name: int64 or string. Not part of the key; when records
	// merge, the first value of each field is kept, as in the Datadog agent.
	Extra map[string]any
}

// key holds the fields that make two records the same flow: the Datadog
// agent's aggregation fields plus the direction, so an ingress and an egress
// record of the same 5-tuple stay apart instead of taking the first one's
// direction. A comparable struct is used instead of a hash so two different
// flows can never be merged by a hash collision.
type key struct {
	namespace  string
	direction  uint32
	exporter   netip.Addr
	srcAddr    netip.Addr
	dstAddr    netip.Addr
	srcPort    int32
	dstPort    int32
	ipProtocol uint32
	tos        uint32
	inIf       uint32
}

func (f *Flow) key() key {
	return key{
		namespace:  f.Namespace,
		direction:  f.Direction,
		exporter:   f.Exporter,
		srcAddr:    f.SrcAddr,
		dstAddr:    f.DstAddr,
		srcPort:    f.SrcPort,
		dstPort:    f.DstPort,
		ipProtocol: f.IPProtocol,
		tos:        f.Tos,
		inIf:       f.InputInterface,
	}
}

// merge adds other, a record of the same key, into f.
func (f *Flow) merge(other *Flow) {
	f.Bytes += other.Bytes
	f.Packets += other.Packets
	f.StartNs = minNonZero(f.StartNs, other.StartNs)
	f.EndNs = max(f.EndNs, other.EndNs)
	f.SequenceNum = max(f.SequenceNum, other.SequenceNum)
	f.TCPFlags |= other.TCPFlags
	if f.SamplingRate == 0 {
		f.SamplingRate = other.SamplingRate
	}
	for k, v := range other.Extra {
		if f.Extra == nil {
			f.Extra = make(map[string]any, len(other.Extra))
		}
		if _, ok := f.Extra[k]; !ok {
			f.Extra[k] = v
		}
	}
}

// minNonZero ignores a zero time: a record without a time must not move the
// start of the merged flow to 1970.
func minNonZero(a, b uint64) uint64 {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	default:
		return min(a, b)
	}
}
