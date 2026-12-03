// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwsnmptrapreceiver // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmptrapreceiver"

import (
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gosnmp/gosnmp"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwsnmptrapreceiver/internal/trapsdb"
)

// The log record follows the Datadog agent's trap payload
// (comp/snmptraps/formatter): a body with snmpTrapOID, snmpTrapName,
// snmpTrapMIB, uptime, the raw variables, and each resolved variable by name
// (enums as text), so pipelines and UIs written for Datadog trap logs work
// unchanged. The device identity is on the resource, like the mwsnmp
// receiver's metrics and inventory.
const (
	sysUpTimeOID     = "1.3.6.1.2.1.1.3.0"
	snmpTrapOIDOID   = "1.3.6.1.6.3.1.1.4.1.0"
	genericTrapsBase = "1.3.6.1.6.3.1.1.5" // v1 generic traps 0..5 are .1 .. .6 here
	linkDownTrapOID  = "1.3.6.1.6.3.1.1.5.3"
	linkUpTrapOID    = "1.3.6.1.6.3.1.1.5.4"

	// logSource is Datadog's ddsource for trap logs.
	logSource = "snmp-traps"
)

// Resource and log attribute keys.
const (
	attrDeviceID        = "device_id"
	attrDeviceIP        = "device_ip"
	attrSNMPDevice      = "snmp_device"
	attrDeviceNamespace = "device_namespace"
	attrServiceName     = "service.name"

	attrSource       = "source"
	attrSNMPVersion  = "snmp_version"
	attrTrapOID      = "snmp_trap_oid"
	attrTrapName     = "snmp_trap_name"
	attrTrapMIB      = "snmp_trap_mib"
	attrPeerAddress  = "network.peer.address"
	attrPeerPort     = "network.peer.port"
	attrNotEnriched  = "snmp_trap_not_enriched"
	reasonNoTrapOID  = "invalid_trap_oid"
	reasonNoUptime   = "invalid_sys_uptime"
	reasonTooFewVars = "invalid_variables"
)

var errFormat = errors.New("malformed notification")

// trap is one received notification.
type trap struct {
	packet   *gosnmp.SnmpPacket
	addr     *net.UDPAddr
	received time.Time
}

// formatStats reports what could not be resolved, for telemetry.
type formatStats struct {
	trapNotEnriched bool
	varsNotEnriched int
}

// formatter builds log records from traps.
type formatter struct {
	db        *trapsdb.DB
	namespace string
	tags      [][2]string
}

func newFormatter(db *trapsdb.DB, namespace string, tags []string) *formatter {
	f := &formatter{db: db, namespace: namespace}
	for _, t := range tags {
		if k, v, ok := strings.Cut(t, ":"); ok {
			f.tags = append(f.tags, [2]string{k, v})
		}
	}
	return f
}

// append adds the trap to ld as one resource (the sending device) with one log
// record. It returns errFormat (wrapped with a reason) for a notification
// missing sysUpTime or snmpTrapOID.
func (f *formatter) append(ld plog.Logs, t trap, scope string) (formatStats, error) {
	body := pcommon.NewMap()
	var stats formatStats
	var trapOID string
	var err error
	if t.packet.Version == gosnmp.Version1 {
		trapOID = f.v1(body, t.packet, &stats)
	} else {
		trapOID, err = f.v2(body, t.packet, &stats)
		if err != nil {
			return stats, err
		}
	}

	rl := ld.ResourceLogs().AppendEmpty()
	res := rl.Resource().Attributes()
	ip := t.addr.IP.String()
	res.PutStr(attrDeviceID, f.namespace+":"+ip)
	res.PutStr(attrDeviceIP, ip)
	res.PutStr(attrSNMPDevice, ip)
	res.PutStr(attrDeviceNamespace, f.namespace)
	res.PutStr(attrServiceName, logSource)
	for _, kv := range f.tags {
		if _, exists := res.Get(kv[0]); !exists {
			res.PutStr(kv[0], kv[1])
		}
	}

	sl := rl.ScopeLogs().AppendEmpty()
	sl.Scope().SetName(scope)
	lr := sl.LogRecords().AppendEmpty()
	ts := pcommon.NewTimestampFromTime(t.received)
	lr.SetTimestamp(ts)
	lr.SetObservedTimestamp(ts)
	num, text := severity(trapOID)
	lr.SetSeverityNumber(num)
	lr.SetSeverityText(text)

	attrs := lr.Attributes()
	attrs.PutStr(attrSource, logSource)
	attrs.PutStr(attrSNMPVersion, versionTag(t.packet.Version))
	attrs.PutStr(attrTrapOID, trapOID)
	if name, ok := body.Get("snmpTrapName"); ok {
		attrs.PutStr(attrTrapName, name.Str())
	}
	if mib, ok := body.Get("snmpTrapMIB"); ok {
		attrs.PutStr(attrTrapMIB, mib.Str())
	}
	if stats.trapNotEnriched {
		attrs.PutBool(attrNotEnriched, true)
	}
	attrs.PutStr(attrPeerAddress, ip)
	attrs.PutInt(attrPeerPort, int64(t.addr.Port))
	body.CopyTo(lr.Body().SetEmptyMap())
	return stats, nil
}

// v1 converts an SNMPv1 trap: its OID comes from the generic and specific trap
// numbers (RFC 3584 section 3.1).
func (f *formatter) v1(body pcommon.Map, p *gosnmp.SnmpPacket, stats *formatStats) string {
	enterprise := trapsdb.NormalizeOID(p.Enterprise)
	var trapOID string
	if p.GenericTrap == 6 {
		trapOID = fmt.Sprintf("%s.0.%d", enterprise, p.SpecificTrap)
	} else {
		trapOID = fmt.Sprintf("%s.%d", genericTrapsBase, p.GenericTrap+1)
	}
	body.PutInt("uptime", int64(p.Timestamp))
	body.PutStr("snmpTrapOID", trapOID)
	f.name(body, trapOID, stats)
	body.PutStr("enterpriseOID", enterprise)
	body.PutInt("genericTrap", int64(p.GenericTrap))
	body.PutInt("specificTrap", int64(p.SpecificTrap))
	f.variables(body, trapOID, p.Variables, stats)
	return trapOID
}

// v2 converts an SNMPv2c/v3 notification: sysUpTime.0 and snmpTrapOID.0 come
// first, then the notification's variables (RFC 3416 section 4.2.6).
func (f *formatter) v2(body pcommon.Map, p *gosnmp.SnmpPacket, stats *formatStats) (string, error) {
	vars := p.Variables
	if len(vars) < 2 {
		return "", fmt.Errorf("%w: %s (%d variables)", errFormat, reasonTooFewVars, len(vars))
	}
	if trapsdb.NormalizeOID(vars[0].Name) != sysUpTimeOID {
		return "", fmt.Errorf("%w: %s", errFormat, reasonNoUptime)
	}
	uptime, ok := vars[0].Value.(uint32)
	if !ok {
		return "", fmt.Errorf("%w: %s (%T)", errFormat, reasonNoUptime, vars[0].Value)
	}
	if trapsdb.NormalizeOID(vars[1].Name) != snmpTrapOIDOID {
		return "", fmt.Errorf("%w: %s", errFormat, reasonNoTrapOID)
	}
	var trapOID string
	switch v := vars[1].Value.(type) {
	case string:
		trapOID = v
	case []byte:
		trapOID = string(v)
	default:
		return "", fmt.Errorf("%w: %s (%T)", errFormat, reasonNoTrapOID, v)
	}
	trapOID = trapsdb.NormalizeOID(trapOID)

	body.PutInt("uptime", int64(uptime))
	body.PutStr("snmpTrapOID", trapOID)
	f.name(body, trapOID, stats)
	f.variables(body, trapOID, vars[2:], stats)
	return trapOID, nil
}

func (f *formatter) name(body pcommon.Map, trapOID string, stats *formatStats) {
	if t, ok := f.db.Trap(trapOID); ok {
		body.PutStr("snmpTrapName", t.Name)
		body.PutStr("snmpTrapMIB", t.MIBName)
		return
	}
	stats.trapNotEnriched = true
}

// variables adds the raw variables ({oid, type, value}) and, for each one the
// database names, the value under that name: enums as text, BITS as the list
// of set bit names.
func (f *formatter) variables(body pcommon.Map, trapOID string, vars []gosnmp.SnmpPDU, stats *formatStats) {
	list := body.PutEmptySlice("variables")
	for _, v := range vars {
		oid := trapsdb.NormalizeOID(v.Name)
		raw := list.AppendEmpty().SetEmptyMap()
		raw.PutStr("oid", oid)
		raw.PutStr("type", typeName(v.Type))

		meta, ok := f.db.Variable(trapOID, oid)
		if !ok {
			stats.varsNotEnriched++
			putValue(raw.PutEmpty("value"), v)
			continue
		}
		switch {
		case len(meta.Enumeration) > 0:
			putValue(raw.PutEmpty("value"), v)
			if i, isInt := v.Value.(int); isInt {
				if text, found := meta.Enumeration[i]; found {
					body.PutStr(meta.Name, text)
					continue
				}
			}
			putValue(body.PutEmpty(meta.Name), v)
		case len(meta.Bits) > 0:
			b, isBytes := v.Value.([]byte)
			if !isBytes {
				putValue(raw.PutEmpty("value"), v)
				putValue(body.PutEmpty(meta.Name), v)
				continue
			}
			raw.PutStr("value", fmt.Sprintf("0x%X", b))
			bits := body.PutEmptySlice(meta.Name)
			for pos := 0; pos < len(b)*8; pos++ {
				if b[pos/8]&(0x80>>(pos%8)) == 0 {
					continue
				}
				if name, found := meta.Bits[pos]; found {
					bits.AppendEmpty().SetStr(name)
				} else {
					bits.AppendEmpty().SetInt(int64(pos))
				}
			}
		default:
			putValue(raw.PutEmpty("value"), v)
			putValue(body.PutEmpty(meta.Name), v)
		}
	}
}

// putValue stores a variable's value. Text that is not valid UTF-8 (a MAC
// address, binary data) is stored as hex, since OTLP strings must be UTF-8.
func putValue(dst pcommon.Value, v gosnmp.SnmpPDU) {
	switch x := v.Value.(type) {
	case nil:
	case []byte:
		if utf8.Valid(x) {
			dst.SetStr(string(x))
		} else {
			dst.SetStr(fmt.Sprintf("0x%X", x))
		}
	case string:
		if v.Type == gosnmp.ObjectIdentifier {
			x = trapsdb.NormalizeOID(x)
		}
		dst.SetStr(x)
	case int:
		dst.SetInt(int64(x))
	case int64:
		dst.SetInt(x)
	case uint:
		setUint(dst, uint64(x))
	case uint32:
		dst.SetInt(int64(x))
	case uint64:
		setUint(dst, x)
	case float32:
		dst.SetDouble(float64(x))
	case float64:
		dst.SetDouble(x)
	case bool:
		dst.SetBool(x)
	default:
		dst.SetStr(fmt.Sprint(x))
	}
}

// setUint keeps a Counter64 above the int64 range exact, as a decimal string.
func setUint(dst pcommon.Value, x uint64) {
	if x > math.MaxInt64 {
		dst.SetStr(fmt.Sprint(x))
		return
	}
	dst.SetInt(int64(x))
}

// severity sets the log status as Datadog's backend does for trap logs:
// linkDown is an error, linkUp is "ok", every other trap is info.
func severity(trapOID string) (plog.SeverityNumber, string) {
	switch trapOID {
	case linkDownTrapOID:
		return plog.SeverityNumberError, "error"
	case linkUpTrapOID:
		return plog.SeverityNumberInfo, "ok"
	}
	return plog.SeverityNumberInfo, "info"
}

func versionTag(v gosnmp.SnmpVersion) string {
	switch v {
	case gosnmp.Version3:
		return "3"
	case gosnmp.Version2c:
		return "2"
	case gosnmp.Version1:
		return "1"
	}
	return "unknown"
}

// typeName names an SNMP type as the Datadog agent does.
func typeName(t gosnmp.Asn1BER) string {
	switch t {
	case gosnmp.Boolean:
		return "boolean"
	case gosnmp.Integer, gosnmp.Uinteger32:
		return "integer"
	case gosnmp.OctetString, gosnmp.BitString:
		return "string"
	case gosnmp.Null:
		return "null"
	case gosnmp.ObjectIdentifier:
		return "oid"
	case gosnmp.ObjectDescription:
		return "object-description"
	case gosnmp.IPAddress:
		return "ip-address"
	case gosnmp.Counter32:
		return "counter32"
	case gosnmp.Gauge32:
		return "gauge32"
	case gosnmp.TimeTicks:
		return "time-ticks"
	case gosnmp.Opaque, gosnmp.OpaqueFloat, gosnmp.OpaqueDouble:
		return "opaque"
	case gosnmp.NsapAddress:
		return "nsap-address"
	case gosnmp.Counter64:
		return "counter64"
	case gosnmp.NoSuchObject:
		return "no-such-object"
	case gosnmp.NoSuchInstance:
		return "no-such-instance"
	case gosnmp.EndOfMibView:
		return "end-of-mib-view"
	case gosnmp.UnknownType:
		return "unknown-type"
	}
	return "other"
}
