// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !solaris

package mwnetflowreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver"

import (
	"bytes"

	"github.com/netsampler/goflow2/v2/decoders/netflow"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"
)

// NetFlow v9 / IPFIX fields that goflow2 v2 does not put in its flow message.
// The Datadog agent reads all of them (goflow2 v1 decodes field 61 itself; the
// biflow fields are its built-in mappings, comp/netflow/goflowlib/netflowstate).
const (
	fieldFlowDirection    = 61  // 0 ingress, 1 egress
	fieldInitiatorOctets  = 231 // biflow: bytes from the initiator
	fieldResponderOctets  = 232 // biflow: bytes from the responder
	fieldInitiatorPackets = 298
	fieldResponderPackets = 299
)

// recordExtras holds those fields for one data record.
type recordExtras struct {
	direction                      uint32
	hasDirection                   bool
	initOctets, respOctets         uint64
	initPackets, respPackets       uint64
	hasInitOctets, hasRespOctets   bool
	hasInitPackets, hasRespPackets bool
	mapped                         []mappedValue
}

// packetExtras reads the extra fields of every data record of a NetFlow v9 or
// IPFIX packet, in packet order. goflow2 makes one flow message per data
// record in that same order, so extras[i] belongs to message i. Other packet
// types have no such fields and return nil.
//
// mapping lists the extra fields configured for the listener; their bytes are
// copied, as the packet buffer is reused once the packet is decoded.
func packetExtras(msg any, mapping map[uint16]*MappingConfig) []recordExtras {
	var flowSets []any
	switch p := msg.(type) {
	case *netflow.NFv9Packet:
		flowSets = p.FlowSets
	case *netflow.IPFIXPacket:
		flowSets = p.FlowSets
	default:
		return nil
	}
	var out []recordExtras
	for _, fs := range flowSets {
		data, ok := fs.(netflow.DataFlowSet)
		if !ok {
			continue
		}
		for _, rec := range data.Records {
			var e recordExtras
			for _, df := range rec.Values {
				if df.PenProvided {
					continue
				}
				v, ok := df.Value.([]byte)
				if !ok {
					continue
				}
				if m, ok := mapping[df.Type]; ok {
					e.mapped = append(e.mapped, mappedValue{cfg: m, raw: bytes.Clone(v)})
				}
				switch df.Type {
				case fieldFlowDirection:
					e.direction, e.hasDirection = uint32(beUint(v)), true
				case fieldInitiatorOctets:
					e.initOctets, e.hasInitOctets = beUint(v), true
				case fieldResponderOctets:
					e.respOctets, e.hasRespOctets = beUint(v), true
				case fieldInitiatorPackets:
					e.initPackets, e.hasInitPackets = beUint(v), true
				case fieldResponderPackets:
					e.respPackets, e.hasRespPackets = beUint(v), true
				}
			}
			out = append(out, e)
		}
	}
	return out
}

// beUint decodes a big-endian unsigned number of up to 8 bytes.
func beUint(b []byte) uint64 {
	if len(b) > 8 {
		b = b[len(b)-8:]
	}
	var n uint64
	for _, c := range b {
		n = n<<8 | uint64(c)
	}
	return n
}

// applyExtras sets the flow's direction and mapped fields and, with biflow
// parsing on, splits a
// bidirectional record into the initiator's flow and a reversed responder
// flow, as the Datadog agent's splitBiflow does. It returns the reverse flow,
// or nil. The order is the Datadog agent's: field 61, then the mapping (which
// may override it), then the split.
//
// Example: an ASA NSEL record 10.0.0.5:51000 -> 1.1.1.1:443 with initiator
// octets 2,000 and responder octets 90,000 becomes
//
//	10.0.0.5:51000 -> 1.1.1.1:443    2,000 bytes  (direction from the record)
//	1.1.1.1:443    -> 10.0.0.5:51000 90,000 bytes (egress)
func applyExtras(f *flowagg.Flow, e recordExtras, biflow bool) *flowagg.Flow {
	if e.hasDirection {
		f.Direction = e.direction
	}
	applyMapped(f, e.mapped)
	if !biflow || !e.hasInitOctets {
		return nil
	}
	f.Bytes = e.initOctets
	if e.hasInitPackets {
		f.Packets = e.initPackets
	}
	if !e.hasRespOctets || (e.respOctets == 0 && e.respPackets == 0) {
		return nil
	}
	rev := *f
	rev.SrcAddr, rev.DstAddr = f.DstAddr, f.SrcAddr
	rev.SrcPort, rev.DstPort = f.DstPort, f.SrcPort
	rev.SrcMask, rev.DstMask = f.DstMask, f.SrcMask
	rev.SrcMac, rev.DstMac = f.DstMac, f.SrcMac
	rev.InputInterface, rev.OutputInterface = f.OutputInterface, f.InputInterface
	rev.Bytes, rev.Packets = e.respOctets, e.respPackets
	rev.Direction = flowagg.DirectionEgress
	rev.Extra = cloneExtra(f.Extra)
	return &rev
}
