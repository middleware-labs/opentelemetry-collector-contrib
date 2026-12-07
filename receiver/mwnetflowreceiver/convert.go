// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !solaris

package mwnetflowreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver"

import (
	"net/netip"

	protoproducer "github.com/netsampler/goflow2/v2/producer/proto"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"
)

// convertFlow copies a decoded goflow2 record into a flow. Addresses are
// copied into netip.Addr values, so the goflow2 message can go back to its
// pool right after.
func convertFlow(pm *protoproducer.ProtoProducerMessage, namespace string) *flowagg.Flow {
	return &flowagg.Flow{
		Namespace:       namespace,
		Type:            getFlowTypeName(int32(pm.Type)),
		SequenceNum:     pm.SequenceNum,
		SamplingRate:    pm.SamplingRate,
		Exporter:        addr(pm.SamplerAddress),
		StartNs:         pm.TimeFlowStartNs,
		EndNs:           pm.TimeFlowEndNs,
		Bytes:           pm.Bytes,
		Packets:         pm.Packets,
		SrcAddr:         addr(pm.SrcAddr),
		DstAddr:         addr(pm.DstAddr),
		SrcPort:         int32(pm.SrcPort),
		DstPort:         int32(pm.DstPort),
		EtherType:       pm.Etype,
		IPProtocol:      pm.Proto,
		TCPFlags:        pm.TcpFlags,
		Tos:             pm.IpTos,
		InputInterface:  pm.InIf,
		OutputInterface: pm.OutIf,
		SrcMask:         pm.SrcNet,
		DstMask:         pm.DstNet,
		NextHop:         addr(pm.NextHop),
		SrcMac:          pm.SrcMac,
		DstMac:          pm.DstMac,
	}
}

// addr parses an address; an IPv4-mapped IPv6 address becomes IPv4, so the
// same exporter has one ID whatever socket it arrived on.
func addr(b []byte) netip.Addr {
	a, ok := netip.AddrFromSlice(b)
	if !ok {
		return netip.Addr{}
	}
	return a.Unmap()
}
