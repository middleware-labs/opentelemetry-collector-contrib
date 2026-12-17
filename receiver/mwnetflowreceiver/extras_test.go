// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !solaris

package mwnetflowreceiver

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/receiver/receivertest"

	"github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"
)

// tfield is one template field: IANA element ID and length.
type tfield struct{ typ, length uint16 }

// record values by element ID; numbers are encoded big-endian to the field's
// length, addresses are given as 4 bytes.
type record map[uint16]any

func encodeRecord(fields []tfield, r record) []byte {
	var out []byte
	for _, f := range fields {
		b := make([]byte, f.length)
		switch v := r[f.typ].(type) {
		case [4]byte:
			copy(b, v[:])
		case int:
			n := uint64(v)
			for i := int(f.length) - 1; i >= 0; i-- {
				b[i] = byte(n)
				n >>= 8
			}
		}
		out = append(out, b...)
	}
	return out
}

// templatePacket builds a NetFlow v9 (version 9) or IPFIX (version 10) packet
// with one template set (ID 256) and one data set of records.
func templatePacket(version uint16, fields []tfield, recs ...record) []byte {
	be := binary.BigEndian
	setTemplate, setData := uint16(0), uint16(256)
	if version == 10 {
		setTemplate = 2
	}
	tmpl := make([]byte, 8+4*len(fields))
	be.PutUint16(tmpl[0:], setTemplate)
	be.PutUint16(tmpl[2:], uint16(len(tmpl)))
	be.PutUint16(tmpl[4:], 256)
	be.PutUint16(tmpl[6:], uint16(len(fields)))
	for i, f := range fields {
		be.PutUint16(tmpl[8+4*i:], f.typ)
		be.PutUint16(tmpl[10+4*i:], f.length)
	}
	data := []byte{0, 0, 0, 0}
	for _, r := range recs {
		data = append(data, encodeRecord(fields, r)...)
	}
	for len(data)%4 != 0 {
		data = append(data, 0)
	}
	be.PutUint16(data[0:], setData)
	be.PutUint16(data[2:], uint16(len(data)))

	var hdr []byte
	if version == 10 {
		hdr = make([]byte, 16)
		be.PutUint16(hdr[0:], 10)
		be.PutUint16(hdr[2:], uint16(16+len(tmpl)+len(data)))
		be.PutUint32(hdr[4:], uint32(time.Now().Unix()))
		be.PutUint32(hdr[8:], 1)  // sequence
		be.PutUint32(hdr[12:], 7) // observation domain
	} else {
		hdr = make([]byte, 20)
		be.PutUint16(hdr[0:], 9)
		be.PutUint16(hdr[2:], uint16(1+len(recs)))
		be.PutUint32(hdr[4:], 100_000)
		be.PutUint32(hdr[8:], uint32(time.Now().Unix()))
		be.PutUint32(hdr[12:], 1)
		be.PutUint32(hdr[16:], 7)
	}
	return append(append(hdr, tmpl...), data...)
}

var baseFields = []tfield{{8, 4}, {12, 4}, {7, 2}, {11, 2}, {4, 1}, {1, 4}, {2, 4}, {10, 2}, {14, 2}}

// baseRecord is a TCP record from source port 51000.
func baseRecord(src, dst [4]byte, dport, bytes, packets int) record {
	return record{8: src, 12: dst, 7: 51000, 11: dport, 4: 6, 1: bytes, 2: packets, 10: 3, 14: 4}
}

// Field 61 sets flow.direction; records without it are ingress. The direction
// is part of the key, so the ingress and egress records of one 5-tuple stay
// two flows.
func TestDirectionFromField61(t *testing.T) {
	for _, version := range []uint16{9, 10} {
		t.Run(map[uint16]string{9: "netflow9", 10: "ipfix"}[version], func(t *testing.T) {
			cfg := testConfig(t)
			r, sink := startReceiver(t, cfg, true, defaultTick)

			fields := append(append([]tfield{}, baseFields...), tfield{61, 1})
			in := baseRecord([4]byte{10, 0, 0, 5}, [4]byte{10, 0, 0, 9}, 443, 100, 1)
			in[61] = 0
			out := baseRecord([4]byte{10, 0, 0, 5}, [4]byte{10, 0, 0, 9}, 443, 300, 3)
			out[61] = 1
			send(t, cfg.Listeners[0].Port, templatePacket(version, fields, in, out, out))
			require.Eventually(t, func() bool { return r.agg.Received() == 3 }, 5*time.Second, 10*time.Millisecond)
			require.NoError(t, r.Shutdown(t.Context()))

			byDir := map[string]int64{}
			for _, lr := range allRecords(sink) {
				byDir[strAttr(t, lr, "flow.direction")] += intAttr(t, lr, "flow.io.bytes")
			}
			assert.Equal(t, map[string]int64{"ingress": 100, "egress": 600}, byDir)
			assert.Equal(t, 2, sink.LogRecordCount())
		})
	}
}

func TestNetFlowV5IsIngress(t *testing.T) {
	cfg := testConfig(t)
	r, sink := startReceiver(t, cfg, true, defaultTick)
	send(t, cfg.Listeners[0].Port, netflowV5(1, 0, v5Record{src: [4]byte{10, 0, 0, 1}, dst: [4]byte{10, 0, 0, 2}, srcPort: 1, dstPort: 2, proto: 6, bytes: 5, packets: 1}))
	require.Eventually(t, func() bool { return r.agg.Received() == 1 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, r.Shutdown(t.Context()))
	all := allRecords(sink)
	require.Len(t, all, 1)
	assert.Equal(t, "ingress", strAttr(t, all[0], "flow.direction"))
}

// A biflow record (initiator / responder octets, as Cisco ASA NSEL sends) is
// split into two flows when enable_biflow_parsing is on, and left as one flow
// with its own byte count when it is off.
func TestBiflowParsing(t *testing.T) {
	fields := append(append([]tfield{}, baseFields...), tfield{231, 8}, tfield{232, 8}, tfield{298, 8}, tfield{299, 8})
	rec := baseRecord([4]byte{10, 0, 0, 5}, [4]byte{1, 1, 1, 1}, 443, 0, 0)
	rec[231], rec[232], rec[298], rec[299] = 2000, 90000, 20, 70

	t.Run("on", func(t *testing.T) {
		cfg := testConfig(t)
		cfg.Listeners[0].EnableBiflowParsing = true
		r, sink := startReceiver(t, cfg, true, defaultTick)
		send(t, cfg.Listeners[0].Port, templatePacket(10, fields, rec))
		require.Eventually(t, func() bool { return r.agg.Received() == 2 }, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, r.Shutdown(t.Context()))

		got := records(sink)
		require.Len(t, got, 2)
		fwd := got["10.0.0.5:51000>1.1.1.1:443"]
		assert.Equal(t, int64(2000), intAttr(t, fwd, "flow.io.bytes"))
		assert.Equal(t, int64(20), intAttr(t, fwd, "flow.io.packets"))
		assert.Equal(t, "ingress", strAttr(t, fwd, "flow.direction"))
		rev := got["1.1.1.1:443>10.0.0.5:51000"]
		assert.Equal(t, int64(90000), intAttr(t, rev, "flow.io.bytes"))
		assert.Equal(t, int64(70), intAttr(t, rev, "flow.io.packets"))
		assert.Equal(t, "egress", strAttr(t, rev, "flow.direction"))
		assert.Equal(t, int64(4), intAttr(t, rev, "flow.in_if"), "interfaces are swapped too")
		assert.Equal(t, int64(3), intAttr(t, rev, "flow.out_if"))
	})

	t.Run("off", func(t *testing.T) {
		cfg := testConfig(t)
		r, sink := startReceiver(t, cfg, true, defaultTick)
		send(t, cfg.Listeners[0].Port, templatePacket(10, fields, rec))
		require.Eventually(t, func() bool { return r.agg.Received() == 1 }, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, r.Shutdown(t.Context()))
		assert.Equal(t, 1, sink.LogRecordCount())
	})
}

// With reverse DNS on, private addresses get their PTR name; public ones are
// not looked up.
func TestReverseDNSEnrichment(t *testing.T) {
	cfg := testConfig(t)
	cfg.ReverseDNSEnrichmentEnabled = true
	sink := &consumertest.LogsSink{}
	r, err := newReceiver(*cfg, receivertest.NewNopSettings(componentType), sink)
	require.NoError(t, err)
	looked := map[string]bool{}
	lookups := make(chan string, 10)
	r.lookup = func(_ context.Context, a string) ([]string, error) {
		lookups <- a
		if a == "10.0.0.1" {
			return []string{"laptop-7.corp.local."}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: a, IsNotFound: true}
	}
	require.NoError(t, r.Start(t.Context(), componenttest.NewNopHost()))

	send(t, cfg.Listeners[0].Port, netflowV5(1, 0, v5Record{src: [4]byte{10, 0, 0, 1}, dst: [4]byte{8, 8, 8, 8}, srcPort: 5000, dstPort: 53, proto: 17, bytes: 80, packets: 1}))
	select {
	case a := <-lookups:
		looked[a] = true
	case <-time.After(5 * time.Second):
		t.Fatal("no lookup for the new flow's private address")
	}
	require.Eventually(t, func() bool { return r.hostname(netip.MustParseAddr("10.0.0.1")) != "" }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, r.Shutdown(t.Context()))

	assert.Equal(t, map[string]bool{"10.0.0.1": true}, looked, "8.8.8.8 is public: not looked up")
	m := records(sink)["10.0.0.1:5000>8.8.8.8:53"]
	assert.Equal(t, "laptop-7.corp.local", strAttr(t, m, "source.reverse_dns_hostname"))
	_, ok := m.Attributes().Get("destination.reverse_dns_hostname")
	assert.False(t, ok)
}

func TestReverseDNSOffByDefault(t *testing.T) {
	cfg := testConfig(t)
	r, _ := startReceiver(t, cfg, true, defaultTick)
	assert.Nil(t, r.rdns)
	assert.Empty(t, r.hostname(netip.MustParseAddr("10.0.0.1")))
}

func TestApplyExtrasWithoutResponder(t *testing.T) {
	f := &flowagg.Flow{Bytes: 10, Packets: 1}
	rev := applyExtras(f, recordExtras{hasInitOctets: true, initOctets: 500, hasRespOctets: true}, true)
	assert.Nil(t, rev, "a responder with no traffic makes no reverse flow")
	assert.Equal(t, uint64(500), f.Bytes)
	assert.Equal(t, uint64(1), f.Packets, "packets are kept when the initiator packet count is missing")
}

// allRecords returns every log record the sink got.
func allRecords(sink *consumertest.LogsSink) []plog.LogRecord {
	var out []plog.LogRecord
	for _, l := range sink.AllLogs() {
		for i := 0; i < l.ResourceLogs().Len(); i++ {
			sls := l.ResourceLogs().At(i).ScopeLogs()
			for j := 0; j < sls.Len(); j++ {
				lrs := sls.At(j).LogRecords()
				for k := 0; k < lrs.Len(); k++ {
					out = append(out, lrs.At(k))
				}
			}
		}
	}
	return out
}

func TestBeUint(t *testing.T) {
	assert.Equal(t, uint64(1), beUint([]byte{1}))
	assert.Equal(t, uint64(0x0102), beUint([]byte{1, 2}))
	assert.Equal(t, uint64(0x0102030405060708), beUint([]byte{9, 1, 2, 3, 4, 5, 6, 7, 8}))
}

func flowFor(extra map[string]any) *flowagg.Flow {
	return &flowagg.Flow{Bytes: 1, Packets: 1, Extra: extra}
}

func TestMacString(t *testing.T) {
	assert.Equal(t, "00:1b:54:aa:0f:01", macString(0x001b54aa0f01))
	assert.Equal(t, "ff:ff:ff:ff:ff:ff", macString(0xffffffffffff))
	assert.Equal(t, "00:00:00:00:00:01", macString(1))
}
