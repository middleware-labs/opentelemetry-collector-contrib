// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwnetflowreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver"

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"
)

// MappingConfig collects one more NetFlow v9 / IPFIX field, as the Datadog
// agent's listeners[].mapping does.
//
//	mapping:
//	  - field: 95                  # IANA element ID (here: applicationId)
//	    destination: application_id
//	    type: integer
//
// adds the attribute application_id to every flow from that listener.
type MappingConfig struct {
	// Field is the element ID. Enterprise (PEN) fields are not supported, as
	// in the Datadog agent.
	Field uint16 `mapstructure:"field"`
	// Destination is the attribute name. A Datadog default field name (see
	// defaultFieldTypes) replaces that built-in value instead, for example
	// destination.port for an exporter that puts the port in another field.
	Destination string `mapstructure:"destination"`
	// Type is how the value is decoded: integer, string (trailing NUL bytes
	// removed) or hex (the default).
	Type string `mapstructure:"type"`
	// Endianness of an integer: big (default) or little.
	Endianness string `mapstructure:"endianness"`
}

const (
	mappingTypeInteger = "integer"
	mappingTypeString  = "string"
	mappingTypeHex     = "hex"

	endianBig    = "big"
	endianLittle = "little"
)

// defaultFieldTypes are the Datadog agent's default payload fields that a
// mapping can override (comp/netflow/common.DefaultFieldTypes), with the type
// each must be decoded as. Addresses are hex: the raw bytes are the address.
var defaultFieldTypes = map[string]string{
	"direction":         mappingTypeInteger,
	"start":             mappingTypeInteger,
	"end":               mappingTypeInteger,
	"bytes":             mappingTypeInteger,
	"packets":           mappingTypeInteger,
	"ether_type":        mappingTypeInteger,
	"ip_protocol":       mappingTypeInteger,
	"exporter.ip":       mappingTypeHex,
	"source.ip":         mappingTypeHex,
	"source.port":       mappingTypeInteger,
	"source.mask":       mappingTypeInteger,
	"source.mac":        mappingTypeInteger,
	"destination.ip":    mappingTypeHex,
	"destination.port":  mappingTypeInteger,
	"destination.mask":  mappingTypeInteger,
	"destination.mac":   mappingTypeInteger,
	"ingress.interface": mappingTypeInteger,
	"egress.interface":  mappingTypeInteger,
	"tcp_flags":         mappingTypeInteger,
	"next_hop.ip":       mappingTypeHex,
	"tos":               mappingTypeInteger,
}

// reservedAttributes are the receiver's own attribute names: a mapping may
// not write over them.
var reservedAttributes = []string{
	attrSourceAddress, attrSourcePort, attrDestinationAddress, attrDestinationPort,
	attrNetworkTransport, attrNetworkType, attrBytes, attrPackets, attrSamplingRate,
	attrType, attrStart, attrEnd, attrSequenceNum, attrIPProtocol, attrTCPFlags,
	attrIPTos, attrDSCP, attrDSCPName, attrInIf, attrOutIf, attrSrcMask, attrDstMask, attrNextHop,
	attrDirection, attrSourceHostname, attrDestinationHostname, attrSourceMAC, attrDestinationMAC,
	attrExporterAddress, attrNamespace, attrDeviceID,
}

// applyMappingDefaults fills in the type and endianness, and forces the type
// of a Datadog default field, as the Datadog agent does. It returns a warning
// for each forced type.
func applyMappingDefaults(ms []MappingConfig) []string {
	var warnings []string
	for i := range ms {
		m := &ms[i]
		if m.Type == "" {
			m.Type = mappingTypeHex
		}
		if m.Endianness == "" {
			m.Endianness = endianBig
		}
		if want, ok := defaultFieldTypes[m.Destination]; ok && m.Type != want {
			warnings = append(warnings, fmt.Sprintf("mapping of field %d to %s: type %s is used instead of %s", m.Field, m.Destination, want, m.Type))
			m.Type = want
		}
	}
	return warnings
}

// isReserved tells whether a destination would write over one of the
// receiver's own attributes. A Datadog default field name is allowed even when
// it is also an attribute name (source.port, destination.port): it replaces
// the flow's value, it does not add an attribute.
func isReserved(dest string) bool {
	if _, ok := defaultFieldTypes[dest]; ok {
		return false
	}
	return slices.Contains(reservedAttributes, dest)
}

func validateMappings(scheme string, ms []MappingConfig) error {
	if len(ms) == 0 {
		return nil
	}
	if isSFlow(scheme) {
		return errors.New("mapping is only for NetFlow v9 / IPFIX, not sFlow")
	}
	var errs []error
	fields := map[uint16]bool{}
	dests := map[string]bool{}
	for j, m := range ms {
		switch {
		case m.Field == 0:
			errs = append(errs, fmt.Errorf("mapping[%d]: field is required", j))
		case fields[m.Field]:
			errs = append(errs, fmt.Errorf("mapping[%d]: field %d is mapped twice", j, m.Field))
		}
		fields[m.Field] = true
		switch {
		case m.Destination == "":
			errs = append(errs, fmt.Errorf("mapping[%d]: destination is required", j))
		case isReserved(m.Destination):
			errs = append(errs, fmt.Errorf("mapping[%d]: destination %q is an attribute the receiver sets itself", j, m.Destination))
		case dests[m.Destination]:
			errs = append(errs, fmt.Errorf("mapping[%d]: destination %q is used twice", j, m.Destination))
		}
		dests[m.Destination] = true
		if !slices.Contains([]string{"", mappingTypeInteger, mappingTypeString, mappingTypeHex}, m.Type) {
			errs = append(errs, fmt.Errorf("mapping[%d]: type must be integer, string or hex, got %q", j, m.Type))
		}
		if !slices.Contains([]string{"", endianBig, endianLittle}, m.Endianness) {
			errs = append(errs, fmt.Errorf("mapping[%d]: endianness must be big or little, got %q", j, m.Endianness))
		}
	}
	return errors.Join(errs...)
}

// mappedValue is one mapped field of one record. The bytes are copied out of
// the packet, whose buffer goflow2 reuses.
type mappedValue struct {
	cfg *MappingConfig
	raw []byte
}

// applyMapped sets mapped values on the flow: a default field replaces the
// built-in value, anything else becomes an extra attribute.
func applyMapped(f *flowagg.Flow, values []mappedValue) {
	for _, v := range values {
		if _, ok := defaultFieldTypes[v.cfg.Destination]; ok {
			setDefaultField(f, v.cfg.Destination, v)
			continue
		}
		if f.Extra == nil {
			f.Extra = map[string]any{}
		}
		f.Extra[v.cfg.Destination] = decodeExtra(v)
	}
}

// decodeExtra decodes an extra attribute: int64, string or hex string.
func decodeExtra(v mappedValue) any {
	switch v.cfg.Type {
	case mappingTypeInteger:
		return int64(decodeUint(v))
	case mappingTypeString:
		return string(bytes.Trim(v.raw, "\x00"))
	default:
		return hex.EncodeToString(v.raw)
	}
}

func decodeUint(v mappedValue) uint64 {
	if v.cfg.Endianness == endianLittle {
		b := slices.Clone(v.raw)
		slices.Reverse(b)
		return beUint(b)
	}
	return beUint(v.raw)
}

func setDefaultField(f *flowagg.Flow, dest string, v mappedValue) {
	n := decodeUint(v)
	switch dest {
	case "direction":
		f.Direction = uint32(n)
	case "start":
		f.StartNs = n * 1e9 // the Datadog agent's start and end are in seconds
	case "end":
		f.EndNs = n * 1e9
	case "bytes":
		f.Bytes = n
	case "packets":
		f.Packets = n
	case "ether_type":
		f.EtherType = uint32(n)
	case "ip_protocol":
		f.IPProtocol = uint32(n)
	case "exporter.ip":
		setAddr(&f.Exporter, v.raw)
	case "source.ip":
		setAddr(&f.SrcAddr, v.raw)
	case "source.port":
		f.SrcPort = int32(n)
	case "source.mask":
		f.SrcMask = uint32(n)
	case "source.mac":
		f.SrcMac = n
	case "destination.ip":
		setAddr(&f.DstAddr, v.raw)
	case "destination.port":
		f.DstPort = int32(n)
	case "destination.mask":
		f.DstMask = uint32(n)
	case "destination.mac":
		f.DstMac = n
	case "ingress.interface":
		f.InputInterface = uint32(n)
	case "egress.interface":
		f.OutputInterface = uint32(n)
	case "tcp_flags":
		f.TCPFlags = uint32(n)
	case "next_hop.ip":
		setAddr(&f.NextHop, v.raw)
	case "tos":
		f.Tos = uint32(n)
	}
}

// setAddr keeps the old address when the field is not a valid IPv4 or IPv6
// address.
func setAddr(dst *netip.Addr, b []byte) {
	if a, ok := netip.AddrFromSlice(b); ok {
		*dst = a.Unmap()
	}
}

// cloneExtra copies a flow's extra attributes, so two flows never share a map
// (merging writes to it).
func cloneExtra(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	return maps.Clone(m)
}
