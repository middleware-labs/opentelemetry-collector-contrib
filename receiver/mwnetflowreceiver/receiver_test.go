// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !solaris

package mwnetflowreceiver

import (
	"encoding/binary"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/receiver/receivertest"
)

// v5Record is one NetFlow v5 flow record.
type v5Record struct {
	src, dst         [4]byte
	srcPort, dstPort uint16
	proto, tcpFlags  uint8
	srcMask, dstMask uint8 // NetFlow v5 only
	bytes, packets   uint32
	inIf, outIf      uint16
	srcMac, dstMac   [6]byte // NetFlow v9 only
}

// netflowV5 builds a NetFlow v5 packet. samplingInterval goes in the header's
// low 14 bits, as routers send it.
func netflowV5(seq uint32, samplingInterval uint16, recs ...v5Record) []byte {
	b := make([]byte, 24+48*len(recs))
	be := binary.BigEndian
	be.PutUint16(b[0:], 5)
	be.PutUint16(b[2:], uint16(len(recs)))
	be.PutUint32(b[4:], 100_000) // sysUptime ms
	be.PutUint32(b[8:], uint32(time.Now().Unix()))
	be.PutUint32(b[16:], seq)
	be.PutUint16(b[22:], samplingInterval&0x3fff)
	for i, r := range recs {
		o := 24 + 48*i
		copy(b[o:], r.src[:])
		copy(b[o+4:], r.dst[:])
		be.PutUint16(b[o+12:], r.inIf)
		be.PutUint16(b[o+14:], r.outIf)
		be.PutUint32(b[o+16:], r.packets)
		be.PutUint32(b[o+20:], r.bytes)
		be.PutUint32(b[o+24:], 99_000) // first, sysUptime ms
		be.PutUint32(b[o+28:], 99_900) // last
		be.PutUint16(b[o+32:], r.srcPort)
		be.PutUint16(b[o+34:], r.dstPort)
		b[o+37] = r.tcpFlags
		b[o+38] = r.proto
		b[o+44] = r.srcMask
		b[o+45] = r.dstMask
	}
	return b
}

// netflowV9 builds a NetFlow v9 packet with a template flowset and a data
// flowset using it.
func netflowV9(recs ...v5Record) []byte {
	be := binary.BigEndian
	fields := [][2]uint16{{8, 4}, {12, 4}, {7, 2}, {11, 2}, {4, 1}, {1, 4}, {2, 4}, {10, 2}, {14, 2}, {56, 6}, {80, 6}}
	tmpl := make([]byte, 8+4*len(fields))
	be.PutUint16(tmpl[0:], 0) // template flowset
	be.PutUint16(tmpl[2:], uint16(len(tmpl)))
	be.PutUint16(tmpl[4:], 256)
	be.PutUint16(tmpl[6:], uint16(len(fields)))
	for i, f := range fields {
		be.PutUint16(tmpl[8+4*i:], f[0])
		be.PutUint16(tmpl[10+4*i:], f[1])
	}
	const recLen = 4 + 4 + 2 + 2 + 1 + 4 + 4 + 2 + 2 + 6 + 6
	dataLen := 4 + recLen*len(recs)
	dataLen += (4 - dataLen%4) % 4
	data := make([]byte, dataLen)
	be.PutUint16(data[0:], 256)
	be.PutUint16(data[2:], uint16(dataLen))
	for i, r := range recs {
		o := 4 + recLen*i
		copy(data[o:], r.src[:])
		copy(data[o+4:], r.dst[:])
		be.PutUint16(data[o+8:], r.srcPort)
		be.PutUint16(data[o+10:], r.dstPort)
		data[o+12] = r.proto
		be.PutUint32(data[o+13:], r.bytes)
		be.PutUint32(data[o+17:], r.packets)
		be.PutUint16(data[o+21:], r.inIf)
		be.PutUint16(data[o+23:], r.outIf)
		copy(data[o+25:], r.srcMac[:])
		copy(data[o+31:], r.dstMac[:])
	}
	hdr := make([]byte, 20)
	be.PutUint16(hdr[0:], 9)
	be.PutUint16(hdr[2:], uint16(1+len(recs)))
	be.PutUint32(hdr[4:], 100_000)
	be.PutUint32(hdr[8:], uint32(time.Now().Unix()))
	be.PutUint32(hdr[16:], 1) // source ID
	return append(append(hdr, tmpl...), data...)
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	port := c.LocalAddr().(*net.UDPAddr).Port
	require.NoError(t, c.Close())
	return port
}

func startReceiver(t *testing.T, cfg *Config, jitter bool, tick time.Duration) (*netflowReceiver, *consumertest.LogsSink) {
	t.Helper()
	sink := &consumertest.LogsSink{}
	r, err := newReceiver(*cfg, receivertest.NewNopSettings(componentType), sink)
	require.NoError(t, err)
	r.jitter = jitter
	r.tick = tick
	require.NoError(t, r.Start(t.Context(), componenttest.NewNopHost()))
	t.Cleanup(func() { _ = r.Shutdown(t.Context()) })
	return r, sink
}

func send(t *testing.T, port int, packets ...[]byte) {
	t.Helper()
	c, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	require.NoError(t, err)
	defer c.Close()
	for _, p := range packets {
		_, err := c.Write(p)
		require.NoError(t, err)
	}
}

func testConfig(t *testing.T) *Config {
	cfg := createDefaultConfig()
	cfg.Listeners = []ListenerConfig{{Scheme: "netflow", Hostname: "127.0.0.1", Port: freeUDPPort(t)}}
	return cfg
}

// records returns every log record the sink got, by "src:sport>dst:dport".
func records(sink *consumertest.LogsSink) map[string]plog.LogRecord {
	out := map[string]plog.LogRecord{}
	for _, l := range sink.AllLogs() {
		for i := 0; i < l.ResourceLogs().Len(); i++ {
			sls := l.ResourceLogs().At(i).ScopeLogs()
			for j := 0; j < sls.Len(); j++ {
				lrs := sls.At(j).LogRecords()
				for k := 0; k < lrs.Len(); k++ {
					r := lrs.At(k)
					a := r.Attributes()
					get := func(key string) string { v, _ := a.Get(key); return v.AsString() }
					out[get("source.address")+":"+get("source.port")+">"+get("destination.address")+":"+get("destination.port")] = r
				}
			}
		}
	}
	return out
}

func intAttr(t *testing.T, r plog.LogRecord, key string) int64 {
	t.Helper()
	v, ok := r.Attributes().Get(key)
	require.True(t, ok, "missing %s", key)
	return v.Int()
}

func strAttr(t *testing.T, r plog.LogRecord, key string) string {
	t.Helper()
	v, ok := r.Attributes().Get(key)
	require.True(t, ok, "missing %s", key)
	return v.Str()
}

// Records of one key from several packets are merged into one log record; the
// sampling rate is passed on and the counts are not multiplied. With jitter on
// and a 5 minute interval nothing is due during the test, so the records are
// sent by Shutdown, which flushes everything held.
func TestNetFlowV5MergedAndFlushedOnShutdown(t *testing.T) {
	cfg := testConfig(t)
	r, sink := startReceiver(t, cfg, true, defaultTick)

	a := v5Record{src: [4]byte{10, 99, 0, 1}, dst: [4]byte{10, 99, 0, 2}, srcPort: 5555, dstPort: 443, proto: 6, tcpFlags: 0x02, srcMask: 24, dstMask: 16, bytes: 1000, packets: 10, inIf: 1, outIf: 2}
	b := a
	b.tcpFlags = 0x10
	other := a
	other.dstPort = 80
	other.bytes = 70
	send(t, cfg.Listeners[0].Port,
		netflowV5(1, 100, a, other),
		netflowV5(3, 100, b),
		netflowV5(4, 100, a),
	)
	require.Eventually(t, func() bool { return r.agg.Received() == 4 }, 5*time.Second, 10*time.Millisecond)
	assert.Zero(t, sink.LogRecordCount(), "nothing is due before the flush interval")

	require.NoError(t, r.Shutdown(t.Context()))
	got := records(sink)
	require.Len(t, got, 2)

	m := got["10.99.0.1:5555>10.99.0.2:443"]
	assert.Equal(t, "network.flow", m.EventName())
	assert.Equal(t, int64(3000), intAttr(t, m, "flow.io.bytes"))
	assert.Equal(t, int64(30), intAttr(t, m, "flow.io.packets"))
	assert.Equal(t, int64(100), intAttr(t, m, "flow.sampling_rate"))
	assert.Equal(t, int64(0x12), intAttr(t, m, "flow.tcp_flags"), "0x02 | 0x10, as one byte")
	assert.Equal(t, int64(24), intAttr(t, m, "flow.src_mask"), "the prefix length, not a CIDR")
	assert.Equal(t, int64(16), intAttr(t, m, "flow.dst_mask"))
	assert.Equal(t, int64(4), intAttr(t, m, "flow.sequence_num"))
	assert.Equal(t, int64(6), intAttr(t, m, "flow.ip_protocol"))
	assert.Equal(t, "tcp", strAttr(t, m, "network.transport"))
	assert.Equal(t, "ipv4", strAttr(t, m, "network.type"))
	assert.Equal(t, "netflow5", strAttr(t, m, "flow.type"))
	_, hasMac := m.Attributes().Get("source.mac")
	assert.False(t, hasMac, "NetFlow v5 has no MACs, so none is sent")
	assert.Equal(t, int64(1), intAttr(t, m, "flow.in_if"))
	assert.Equal(t, int64(2), intAttr(t, m, "flow.out_if"))
	assert.Equal(t, "127.0.0.1", strAttr(t, m, "flow.exporter.address"))
	assert.Equal(t, "default", strAttr(t, m, "flow.namespace"))
	assert.Equal(t, "default:127.0.0.1", strAttr(t, m, "flow.device.id"))
	assert.Equal(t, "5555", strAttr(t, m, "source.port"))
	assert.Equal(t, "443", strAttr(t, m, "destination.port"))
	assert.Equal(t, int64(0), intAttr(t, m, "flow.dscp"))
	assert.Equal(t, "CS0", strAttr(t, m, "flow.dscp_name"))
	start, end := intAttr(t, m, "flow.start"), intAttr(t, m, "flow.end")
	assert.LessOrEqual(t, start, end)
	assert.InDelta(t, time.Now().Unix(), end, 3600, "Unix seconds, as in the Datadog payload")
	assert.NotZero(t, m.Timestamp())

	assert.Equal(t, int64(70), intAttr(t, got["10.99.0.1:5555>10.99.0.2:80"], "flow.io.bytes"))
}

// Without jitter a new key is due at once, so the flush loop sends it on its
// next tick; port rollup merges a client's many source ports.
func TestNetFlowV5PeriodicFlushAndPortRollup(t *testing.T) {
	cfg := testConfig(t)
	cfg.Namespace = "site-a"
	_, sink := startReceiver(t, cfg, false, 20*time.Millisecond)

	var recs []v5Record
	for i := range 15 {
		recs = append(recs, v5Record{src: [4]byte{10, 0, 0, 1}, dst: [4]byte{10, 0, 0, 2}, srcPort: uint16(50000 + i), dstPort: 443, proto: 6, bytes: 10, packets: 1})
	}
	send(t, cfg.Listeners[0].Port, netflowV5(1, 0, recs...))

	require.Eventually(t, func() bool {
		total := int64(0)
		for _, r := range records(sink) {
			total += intAttr(t, r, "flow.io.bytes")
		}
		return total == 150
	}, 5*time.Second, 10*time.Millisecond)

	got := records(sink)
	rolled, ok := got["10.0.0.1:*>10.0.0.2:443"]
	require.True(t, ok, "the source port is rolled up to *: %v", keys(got))
	assert.Equal(t, int64(60), intAttr(t, rolled, "flow.io.bytes"), "the 10th to 15th source ports merge")
	assert.Equal(t, int64(0), intAttr(t, rolled, "flow.sampling_rate"), "no sampling announced")
	assert.Equal(t, "site-a:127.0.0.1", strAttr(t, rolled, "flow.device.id"))
}

func TestNetFlowV9(t *testing.T) {
	cfg := testConfig(t)
	r, sink := startReceiver(t, cfg, true, defaultTick)

	rec := v5Record{
		src: [4]byte{192, 168, 1, 10}, dst: [4]byte{8, 8, 8, 8}, srcPort: 40000, dstPort: 53, proto: 17, bytes: 120, packets: 2, inIf: 3, outIf: 4,
		srcMac: [6]byte{0x00, 0x1b, 0x54, 0xaa, 0x0f, 0x01}, dstMac: [6]byte{0xf8, 0x75, 0xa4, 0x00, 0x00, 0xfe},
	}
	send(t, cfg.Listeners[0].Port, netflowV9(rec, rec))
	require.Eventually(t, func() bool { return r.agg.Received() == 2 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, r.Shutdown(t.Context()))

	got := records(sink)
	require.Len(t, got, 1)
	m := got["192.168.1.10:40000>8.8.8.8:53"]
	assert.Equal(t, "netflow9", strAttr(t, m, "flow.type"))
	assert.Equal(t, "udp", strAttr(t, m, "network.transport"))
	assert.Equal(t, int64(240), intAttr(t, m, "flow.io.bytes"))
	assert.Equal(t, int64(3), intAttr(t, m, "flow.in_if"))
	assert.Equal(t, int64(4), intAttr(t, m, "flow.out_if"))
	assert.Equal(t, "00:1b:54:aa:0f:01", strAttr(t, m, "source.mac"))
	assert.Equal(t, "f8:75:a4:00:00:fe", strAttr(t, m, "destination.mac"))
}

// A packet that cannot be decoded does not stop the listener.
func TestBadPacketIsSkipped(t *testing.T) {
	cfg := testConfig(t)
	r, _ := startReceiver(t, cfg, true, defaultTick)
	rec := v5Record{src: [4]byte{10, 0, 0, 1}, dst: [4]byte{10, 0, 0, 2}, srcPort: 1, dstPort: 2, proto: 6, bytes: 1, packets: 1}
	send(t, cfg.Listeners[0].Port, []byte{0, 5, 0, 9, 1, 2}, netflowV5(1, 0, rec))
	require.Eventually(t, func() bool { return r.agg.Received() == 1 }, 5*time.Second, 10*time.Millisecond)
}

// goflow2 sizes the v5 record list from the header count: a packet claiming
// more records than it holds must not turn into empty flows.
func TestNetFlowV5BadCount(t *testing.T) {
	cfg := testConfig(t)
	r, sink := startReceiver(t, cfg, true, defaultTick)
	rec := v5Record{src: [4]byte{10, 0, 0, 1}, dst: [4]byte{10, 0, 0, 2}, srcPort: 1, dstPort: 2, proto: 6, bytes: 1, packets: 1}

	huge := netflowV5(1, 0, rec)
	binary.BigEndian.PutUint16(huge[2:], 40000) // impossible count: packet rejected
	short := netflowV5(2, 0, rec, rec)
	binary.BigEndian.PutUint16(short[2:], 5) // says 5, holds 2: keep the 2
	send(t, cfg.Listeners[0].Port, huge, short, netflowV5(3, 0, rec))

	require.Eventually(t, func() bool { return r.agg.Received() == 3 }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, uint64(3), r.agg.Received())
	require.NoError(t, r.Shutdown(t.Context()))
	assert.Equal(t, 1, sink.LogRecordCount())
}

// A flush larger than maxRecordsPerSend goes out in several ConsumeLogs calls.
func TestSendInChunks(t *testing.T) {
	cfg := testConfig(t)
	cfg.Aggregation.PortRollupDisabled = true
	r, sink := startReceiver(t, cfg, true, defaultTick)
	const keys = maxRecordsPerSend + 50
	var pkts [][]byte
	var recs []v5Record
	for i := range keys {
		recs = append(recs, v5Record{src: [4]byte{10, 1, byte(i >> 8), byte(i)}, dst: [4]byte{10, 2, 0, 1}, srcPort: 1000, dstPort: 443, proto: 6, bytes: 1, packets: 1})
		if len(recs) == maxV5Records || i == keys-1 {
			pkts = append(pkts, netflowV5(uint32(i), 0, recs...))
			recs = nil
		}
	}
	for _, p := range pkts {
		send(t, cfg.Listeners[0].Port, p)
		time.Sleep(50 * time.Microsecond)
	}
	require.Eventually(t, func() bool { return r.agg.Received() == keys }, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, r.Shutdown(t.Context()))
	assert.Equal(t, keys, sink.LogRecordCount())
	require.Len(t, sink.AllLogs(), 2)
	assert.Equal(t, maxRecordsPerSend, sink.AllLogs()[0].LogRecordCount())
}

// A listener that cannot bind (192.0.2.1 is a documentation address, not on
// this host) makes Start fail and leaves nothing running.
func TestStartFailsOnBadAddress(t *testing.T) {
	cfg := createDefaultConfig()
	cfg.Listeners = []ListenerConfig{
		{Scheme: "netflow", Hostname: "127.0.0.1", Port: freeUDPPort(t)},
		{Scheme: "sflow", Hostname: "192.0.2.1", Port: freeUDPPort(t)},
	}
	r, err := newReceiver(*cfg, receivertest.NewNopSettings(componentType), &consumertest.LogsSink{})
	require.NoError(t, err)
	require.Error(t, r.Start(t.Context(), componenttest.NewNopHost()))
	assert.Empty(t, r.udp, "the listener that started is stopped again")
	require.NoError(t, r.Shutdown(t.Context()))
}

func keys(m map[string]plog.LogRecord) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// An ipfix listener decodes IPFIX, and a buffer of 1 between the listener and
// the aggregator slows the listener down without losing flows.
func TestIPFIXSchemeWithSmallBuffer(t *testing.T) {
	cfg := createDefaultConfig()
	cfg.Listeners = []ListenerConfig{{Scheme: "ipfix", Hostname: "127.0.0.1", Port: freeUDPPort(t)}}
	cfg.Aggregation.BufferSize = 1
	r, sink := startReceiver(t, cfg, true, defaultTick)

	var recs []record
	for i := range 20 {
		recs = append(recs, record{8: [4]byte{10, 0, 0, 1}, 12: [4]byte{10, 0, 0, 2}, 7: 40000 + i, 11: 53, 4: 17, 1: 10, 2: 1})
	}
	send(t, cfg.Listeners[0].Port, templatePacket(10, []tfield{{8, 4}, {12, 4}, {7, 2}, {11, 2}, {4, 1}, {1, 4}, {2, 4}}, recs...))
	require.Eventually(t, func() bool { return r.agg.Received() == 20 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, r.Shutdown(t.Context()))

	total := int64(0)
	for _, lr := range allRecords(sink) {
		total += intAttr(t, lr, "flow.io.bytes")
		assert.Equal(t, "ipfix", strAttr(t, lr, "flow.type"))
	}
	assert.Equal(t, int64(200), total, "no flow is lost through a buffer of 1")
}

// Shutdown returns within stop_timeout even if a listener does not stop.
func TestShutdownStopTimeout(t *testing.T) {
	cfg := testConfig(t)
	cfg.StopTimeout = 50 * time.Millisecond
	r, _ := startReceiver(t, cfg, true, defaultTick)
	r.wg.Add(1) // a listener goroutine that never ends
	defer r.wg.Done()
	start := time.Now()
	require.NoError(t, r.Shutdown(t.Context()))
	assert.Less(t, time.Since(start), 2*time.Second)
}
