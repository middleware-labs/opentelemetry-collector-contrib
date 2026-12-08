// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package mwsnmptrapreceiver

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/receiver/receivertest"
)

const (
	ifIndexOID       = "1.3.6.1.2.1.2.2.1.1"
	ifAdminStatusOID = "1.3.6.1.2.1.2.2.1.7"
	ifOperStatusOID  = "1.3.6.1.2.1.2.2.1.8"
	linkDownOID      = "1.3.6.1.6.3.1.1.5.3"
	linkUpOID        = "1.3.6.1.6.3.1.1.5.4"
)

func freePort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	port := c.LocalAddr().(*net.UDPAddr).Port
	require.NoError(t, c.Close())
	return port
}

func start(t *testing.T, mutate func(*Config)) (*consumertest.LogsSink, int) {
	t.Helper()
	port := freePort(t)
	cfg := createDefaultConfig()
	cfg.ListenAddress = "127.0.0.1:" + strconv.Itoa(port)
	cfg.CommunityStrings = []string{"public"}
	cfg.Tags = []string{"geolocation:mumbai-dc1"}
	if mutate != nil {
		mutate(cfg)
	}
	sink := new(consumertest.LogsSink)
	r, err := newReceiver(*cfg, receivertest.NewNopSettings(componentType), sink)
	require.NoError(t, err)
	require.NoError(t, r.Start(context.Background(), componenttest.NewNopHost()))
	t.Cleanup(func() { assert.NoError(t, r.Shutdown(context.Background())) })
	return sink, port
}

func sender(t *testing.T, port int, version gosnmp.SnmpVersion, community string, v3 ...func(*gosnmp.GoSNMP)) *gosnmp.GoSNMP {
	t.Helper()
	g := &gosnmp.GoSNMP{
		Target:    "127.0.0.1",
		Port:      uint16(port),
		Transport: "udp",
		Community: community,
		Version:   version,
		Timeout:   2 * time.Second,
		Retries:   1,
	}
	for _, f := range v3 {
		f(g)
	}
	require.NoError(t, g.Connect())
	t.Cleanup(func() { _ = g.Conn.Close() })
	return g
}

func linkTrap(trapOID string, ifIndex int) gosnmp.SnmpTrap {
	return gosnmp.SnmpTrap{Variables: []gosnmp.SnmpPDU{
		{Name: "." + sysUpTimeOID, Type: gosnmp.TimeTicks, Value: uint32(123456)},
		{Name: "." + snmpTrapOIDOID, Type: gosnmp.ObjectIdentifier, Value: "." + trapOID},
		{Name: "." + ifIndexOID + "." + strconv.Itoa(ifIndex), Type: gosnmp.Integer, Value: ifIndex},
		{Name: "." + ifAdminStatusOID + "." + strconv.Itoa(ifIndex), Type: gosnmp.Integer, Value: 1},
		{Name: "." + ifOperStatusOID + "." + strconv.Itoa(ifIndex), Type: gosnmp.Integer, Value: 2},
	}}
}

func waitRecords(t *testing.T, sink *consumertest.LogsSink, n int) []plog.ResourceLogs {
	t.Helper()
	require.Eventually(t, func() bool { return sink.LogRecordCount() >= n }, 5*time.Second, 10*time.Millisecond)
	var out []plog.ResourceLogs
	for _, ld := range sink.AllLogs() {
		for i := 0; i < ld.ResourceLogs().Len(); i++ {
			out = append(out, ld.ResourceLogs().At(i))
		}
	}
	return out
}

func record(rl plog.ResourceLogs) plog.LogRecord { return rl.ScopeLogs().At(0).LogRecords().At(0) }

func str(t *testing.T, m pcommon.Map, key string) string {
	t.Helper()
	v, ok := m.Get(key)
	require.True(t, ok, "missing %s in %v", key, m.AsRaw())
	return v.AsString()
}

// A v2c linkDown is named from the built-in (Datadog) database, its variables
// are named with enums as text, and the device is identified like the mwsnmp
// receiver's metrics.
func TestV2cLinkDown(t *testing.T) {
	sink, port := start(t, nil)
	_, err := sender(t, port, gosnmp.Version2c, "public").SendTrap(linkTrap(linkDownOID, 3))
	require.NoError(t, err)

	rl := waitRecords(t, sink, 1)[0]
	res := rl.Resource().Attributes()
	assert.Equal(t, "default:127.0.0.1", str(t, res, "device_id"))
	assert.Equal(t, "127.0.0.1", str(t, res, "snmp_device"))
	assert.Equal(t, "default", str(t, res, "device_namespace"))
	assert.Equal(t, "snmp-traps", str(t, res, "service.name"))
	assert.Equal(t, "mumbai-dc1", str(t, res, "geolocation"))

	lr := record(rl)
	assert.Equal(t, "snmp-traps", str(t, lr.Attributes(), "source"))
	assert.Equal(t, "2", str(t, lr.Attributes(), "snmp_version"))
	assert.Equal(t, "linkDown", str(t, lr.Attributes(), "snmp_trap_name"))
	assert.Equal(t, "IF-MIB", str(t, lr.Attributes(), "snmp_trap_mib"))
	assert.NotZero(t, lr.Timestamp())
	assert.Equal(t, plog.SeverityNumberError, lr.SeverityNumber(), "linkDown is an error, as in Datadog")
	assert.Equal(t, "error", lr.SeverityText())

	body := lr.Body().Map()
	assert.Equal(t, linkDownOID, str(t, body, "snmpTrapOID"))
	assert.Equal(t, "linkDown", str(t, body, "snmpTrapName"))
	assert.Equal(t, "123456", str(t, body, "uptime"))
	assert.Equal(t, "3", str(t, body, "ifIndex"))
	assert.Equal(t, "up", str(t, body, "ifAdminStatus"))
	assert.Equal(t, "down", str(t, body, "ifOperStatus"))

	vars, ok := body.Get("variables")
	require.True(t, ok)
	require.Equal(t, 3, vars.Slice().Len())
	first := vars.Slice().At(2).Map()
	assert.Equal(t, ifOperStatusOID+".3", str(t, first, "oid"))
	assert.Equal(t, "integer", str(t, first, "type"))
	assert.Equal(t, "2", str(t, first, "value"), "the raw value stays numeric")
}

// v1/v2c traps with a community not in community_strings are dropped.
func TestUnknownCommunityDropped(t *testing.T) {
	sink, port := start(t, nil)
	_, err := sender(t, port, gosnmp.Version2c, "wrong").SendTrap(linkTrap(linkDownOID, 1))
	require.NoError(t, err)
	_, err = sender(t, port, gosnmp.Version2c, "public").SendTrap(linkTrap(linkUpOID, 2))
	require.NoError(t, err)
	rls := waitRecords(t, sink, 1)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, sink.LogRecordCount())
	assert.Equal(t, "linkUp", str(t, record(rls[0]).Attributes(), "snmp_trap_name"))
	assert.Equal(t, "ok", record(rls[0]).SeverityText(), "linkUp is ok, as in Datadog")
}

// v1 traps: the OID comes from the generic trap number, or from the
// enterprise and specific trap number (RFC 3584).
func TestV1Traps(t *testing.T) {
	sink, port := start(t, nil)
	g := sender(t, port, gosnmp.Version1, "public")
	_, err := g.SendTrap(gosnmp.SnmpTrap{
		Enterprise: ".1.3.6.1.4.1.9", AgentAddress: "127.0.0.1", GenericTrap: 0, Timestamp: 300,
	})
	require.NoError(t, err)
	_, err = g.SendTrap(gosnmp.SnmpTrap{
		Enterprise: ".1.3.6.1.4.1.99999", AgentAddress: "127.0.0.1", GenericTrap: 6, SpecificTrap: 42, Timestamp: 301,
		Variables: []gosnmp.SnmpPDU{{Name: ".1.3.6.1.4.1.99999.5.1", Type: gosnmp.OctetString, Value: []byte("fan 2 failed")}},
	})
	require.NoError(t, err)

	rls := waitRecords(t, sink, 2)
	cold := record(rls[0])
	assert.Equal(t, "1", str(t, cold.Attributes(), "snmp_version"))
	assert.Equal(t, "1.3.6.1.6.3.1.1.5.1", str(t, cold.Attributes(), "snmp_trap_oid"))
	assert.Equal(t, "coldStart", str(t, cold.Attributes(), "snmp_trap_name"))
	assert.Equal(t, "info", cold.SeverityText())
	assert.Equal(t, "0", str(t, cold.Body().Map(), "genericTrap"))

	specific := record(rls[1])
	assert.Equal(t, "1.3.6.1.4.1.99999.0.42", str(t, specific.Attributes(), "snmp_trap_oid"))
	notEnriched, _ := specific.Attributes().Get("snmp_trap_not_enriched")
	assert.True(t, notEnriched.Bool(), "an unknown trap is flagged, and still sent")
	v := specific.Body().Map()
	vars, _ := v.Get("variables")
	assert.Equal(t, "fan 2 failed", str(t, vars.Slice().At(0).Map(), "value"))
}

// SNMPv3 with authentication and privacy, as a configured user.
func TestV3AuthPriv(t *testing.T) {
	sink, port := start(t, func(c *Config) {
		c.Users = []UserV3{{User: "otel", AuthProtocol: "sha256", AuthKey: "authpass123", PrivProtocol: "aes", PrivKey: "privpass123"}}
	})
	g := sender(t, port, gosnmp.Version3, "", func(g *gosnmp.GoSNMP) {
		g.SecurityModel = gosnmp.UserSecurityModel
		g.MsgFlags = gosnmp.AuthPriv
		g.SecurityParameters = &gosnmp.UsmSecurityParameters{
			UserName:                 "otel",
			AuthoritativeEngineID:    "8000000001020304",
			AuthenticationProtocol:   gosnmp.SHA256,
			AuthenticationPassphrase: "authpass123",
			PrivacyProtocol:          gosnmp.AES,
			PrivacyPassphrase:        "privpass123",
		}
	})
	_, err := g.SendTrap(linkTrap(linkDownOID, 7))
	require.NoError(t, err)
	lr := record(waitRecords(t, sink, 1)[0])
	assert.Equal(t, "3", str(t, lr.Attributes(), "snmp_version"))
	assert.Equal(t, "down", str(t, lr.Body().Map(), "ifOperStatus"))
}

// A v2c inform is acknowledged, then emitted like a trap.
func TestV2cInform(t *testing.T) {
	sink, port := start(t, nil)
	tr := linkTrap(linkUpOID, 4)
	tr.IsInform = true
	_, err := sender(t, port, gosnmp.Version2c, "public").SendTrap(tr)
	require.NoError(t, err, "the inform must be acknowledged")
	assert.Equal(t, "linkUp", str(t, record(waitRecords(t, sink, 1)[0]).Attributes(), "snmp_trap_name"))
}

// Customer database files are loaded after the built-in one and win; enums and
// BITS are resolved.
func TestCustomTrapsDB(t *testing.T) {
	sink, port := start(t, func(c *Config) { c.TrapsDB.Dirs = []string{"testdata/traps_db"} })
	g := sender(t, port, gosnmp.Version2c, "public")
	_, err := g.SendTrap(gosnmp.SnmpTrap{Variables: []gosnmp.SnmpPDU{
		{Name: "." + sysUpTimeOID, Type: gosnmp.TimeTicks, Value: uint32(5)},
		{Name: "." + snmpTrapOIDOID, Type: gosnmp.ObjectIdentifier, Value: ".1.3.6.1.4.1.99999.0.1"},
		{Name: ".1.3.6.1.4.1.99999.1.1.0", Type: gosnmp.Counter32, Value: uint(17)},
		{Name: ".1.3.6.1.4.1.99999.1.2.0", Type: gosnmp.Integer, Value: 2},
		{Name: ".1.3.6.1.4.1.99999.1.3.0", Type: gosnmp.OctetString, Value: []byte{0b10000001}},
	}})
	require.NoError(t, err)
	_, err = g.SendTrap(linkTrap(linkUpOID, 1))
	require.NoError(t, err)

	rls := waitRecords(t, sink, 2)
	flap := record(rls[0])
	assert.Equal(t, "labPortFlap", str(t, flap.Attributes(), "snmp_trap_name"))
	body := flap.Body().Map()
	assert.Equal(t, "17", str(t, body, "labFlapCount"))
	assert.Equal(t, "flapping", str(t, body, "labPortState"))
	alarms, _ := body.Get("labAlarms")
	assert.Equal(t, []any{"power", "temperature"}, alarms.Slice().AsRaw())

	up := record(rls[1])
	assert.Equal(t, "labLinkUp", str(t, up.Attributes(), "snmp_trap_name"), "a user file wins over the built-in database")
	assert.Equal(t, "LAB-OVERRIDE-MIB", str(t, up.Attributes(), "snmp_trap_mib"))
}

func TestConfigValidate(t *testing.T) {
	cfg := createDefaultConfig()
	assert.Error(t, cfg.Validate(), "no community and no user drops everything")
	cfg.CommunityStrings = []string{"public"}
	assert.NoError(t, cfg.Validate())
	assert.Equal(t, "0.0.0.0:9162", cfg.ListenAddress, "Datadog's default")

	bad := *cfg
	bad.Tags = []string{"prod"}
	assert.Error(t, bad.Validate())
	bad = *cfg
	bad.Users = []UserV3{{User: "u", AuthProtocol: "sha", AuthKey: "short"}}
	assert.Error(t, bad.Validate())
	bad = *cfg
	bad.Users = []UserV3{{User: "u", PrivProtocol: "aes", PrivKey: "privpass123"}}
	assert.Error(t, bad.Validate(), "privacy needs authentication")
	bad = *cfg
	bad.ListenAddress = "9162"
	assert.Error(t, bad.Validate())
}
