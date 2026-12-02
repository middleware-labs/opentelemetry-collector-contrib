// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package flowagg

import (
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type flushed struct {
	at    time.Time
	flows []Flow
	stats FlushStats
}

type recorder struct {
	mu      sync.Mutex
	flushes []flushed
}

func (r *recorder) onFlush(at time.Time, flows []*Flow, stats FlushStats) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Flow, len(flows))
	for i, f := range flows {
		out[i] = *f
	}
	r.flushes = append(r.flushes, flushed{at, out, stats})
}

func (r *recorder) last() flushed {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flushes[len(r.flushes)-1]
}

func testConfig() Config {
	return Config{
		FlushInterval:        5 * time.Minute,
		Tick:                 10 * time.Second,
		FlowContextTTL:       5 * time.Minute,
		PortRollupThreshold:  10,
		RollupTrackerRefresh: 5 * time.Minute,
	}
}

func newTestAggregator(cfg Config) (*Aggregator, *recorder) {
	rec := &recorder{}
	a := New(cfg, rec.onFlush)
	a.now = func() time.Time { return t0 }
	return a, rec
}

// flow returns a record from 10.0.0.1 to 10.0.0.2.
func flow(srcPort, dstPort int32, bytes uint64) *Flow {
	return &Flow{
		Namespace:    "default",
		Type:         "netflow_v5",
		Exporter:     netip.MustParseAddr("172.30.0.2"),
		SrcAddr:      netip.MustParseAddr("10.0.0.1"),
		DstAddr:      netip.MustParseAddr("10.0.0.2"),
		SrcPort:      srcPort,
		DstPort:      dstPort,
		IPProtocol:   6,
		Bytes:        bytes,
		Packets:      1,
		SamplingRate: 100,
		StartNs:      uint64(t0.UnixNano()),
		EndNs:        uint64(t0.UnixNano()),
	}
}

func TestMergeSameKey(t *testing.T) {
	a, rec := newTestAggregator(testConfig())

	f1 := flow(5555, 443, 1000)
	f1.TCPFlags = 0x02
	f1.EndNs = uint64(t0.Add(time.Second).UnixNano())
	f2 := flow(5555, 443, 2000)
	f2.TCPFlags = 0x10
	f2.StartNs = uint64(t0.Add(-time.Second).UnixNano())
	f2.EndNs = uint64(t0.Add(3 * time.Second).UnixNano())
	f2.SequenceNum = 7
	f3 := flow(5555, 80, 500) // other key

	a.Add(f1)
	a.Add(f2)
	a.Add(f3)
	a.FlushAt(t0)

	got := rec.last()
	require.Len(t, got.flows, 2)
	byPort := map[int32]Flow{}
	for _, f := range got.flows {
		byPort[f.DstPort] = f
	}
	m := byPort[443]
	assert.Equal(t, uint64(3000), m.Bytes)
	assert.Equal(t, uint64(2), m.Packets)
	assert.Equal(t, uint32(0x12), m.TCPFlags, "flags are OR'ed")
	assert.Equal(t, uint64(t0.Add(-time.Second).UnixNano()), m.StartNs, "earliest start")
	assert.Equal(t, uint64(t0.Add(3*time.Second).UnixNano()), m.EndNs, "latest end")
	assert.Equal(t, uint32(7), m.SequenceNum)
	assert.Equal(t, uint64(100), m.SamplingRate, "sampling rate is kept, counts are not multiplied")
	assert.Equal(t, uint64(500), byPort[80].Bytes)
	assert.Equal(t, uint64(3), a.Received())
	assert.Equal(t, 2, got.stats.Flushed)
}

func TestZeroStartDoesNotMoveStart(t *testing.T) {
	f := flow(1, 2, 1)
	g := flow(1, 2, 1)
	g.StartNs = 0
	f.merge(g)
	assert.Equal(t, uint64(t0.UnixNano()), f.StartNs)
}

// A key is sent once per flush interval, on the same cadence, and forgotten
// after the TTL without traffic.
func TestFlushCadenceAndTTL(t *testing.T) {
	a, rec := newTestAggregator(testConfig())

	a.Add(flow(5555, 443, 100))
	a.FlushAt(t0) // first send: no jitter, so due now
	require.Len(t, rec.last().flows, 1)

	// New traffic one minute later waits for the next slot, t0+5m.
	a.Add(flow(5555, 443, 200))
	a.Add(flow(5555, 443, 300))
	a.FlushAt(t0.Add(time.Minute))
	assert.Empty(t, rec.last().flows)
	a.FlushAt(t0.Add(4*time.Minute + 50*time.Second))
	assert.Empty(t, rec.last().flows)
	a.FlushAt(t0.Add(5 * time.Minute))
	require.Len(t, rec.last().flows, 1)
	assert.Equal(t, uint64(500), rec.last().flows[0].Bytes, "both records of the window are merged")

	// No more traffic: the key is kept one TTL after its last send, then dropped.
	a.FlushAt(t0.Add(10 * time.Minute))
	assert.Equal(t, 1, rec.last().stats.FlowContexts)
	a.FlushAt(t0.Add(10*time.Minute + time.Second))
	a.FlushAt(t0.Add(10*time.Minute + 2*time.Second))
	assert.Equal(t, 0, rec.last().stats.FlowContexts)
}

func TestJitterSpreadsFirstSend(t *testing.T) {
	cfg := testConfig()
	cfg.Jitter = true
	a, _ := newTestAggregator(cfg)
	for i := range 200 {
		a.Add(flow(int32(i), 443, 1))
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var early, late int
	for _, c := range a.flows {
		d := c.nextFlush.Sub(t0)
		require.GreaterOrEqual(t, d, time.Duration(0))
		require.Less(t, d, cfg.FlushInterval)
		if d < cfg.FlushInterval/2 {
			early++
		} else {
			late++
		}
	}
	assert.Positive(t, early)
	assert.Positive(t, late)
}

// A client opening many connections to one server port: after threshold
// source ports, the source port is rolled up and the flows merge.
func TestPortRollup(t *testing.T) {
	a, rec := newTestAggregator(testConfig())
	for i := range 20 {
		a.Add(flow(int32(50000+i), 443, 10))
	}
	a.FlushAt(t0)
	flows := rec.last().flows

	var rolled *Flow
	total := uint64(0)
	for i := range flows {
		total += flows[i].Bytes
		assert.Equal(t, int32(443), flows[i].DstPort, "the server port is kept")
		if flows[i].SrcPort == EphemeralPort {
			rolled = &flows[i]
		}
	}
	require.NotNil(t, rolled)
	assert.Equal(t, uint64(200), total, "no bytes are lost")
	assert.Less(t, len(flows), 20)
	assert.Equal(t, uint64(110), rolled.Bytes, "flows from the 10th port on merge into 10.0.0.1:* -> :443")
}

func TestPortRollupDisabled(t *testing.T) {
	cfg := testConfig()
	cfg.PortRollupDisabled = true
	a, rec := newTestAggregator(cfg)
	for i := range 20 {
		a.Add(flow(int32(50000+i), 443, 10))
	}
	a.FlushAt(t0)
	assert.Len(t, rec.last().flows, 20)
}

func TestPortRollupForgetsOldPorts(t *testing.T) {
	s := newPortRollupStore(3)
	src, dst := netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("10.0.0.2")
	for p := range uint16(3) {
		s.add(src, dst, 40000+p, 53)
	}
	assert.Equal(t, ephemeralSourcePort, s.isEphemeral(src, dst, 40000, 53))
	s.refresh()
	assert.Equal(t, ephemeralSourcePort, s.isEphemeral(src, dst, 40000, 53), "kept for one more refresh")
	s.refresh()
	assert.Equal(t, noEphemeralPort, s.isEphemeral(src, dst, 40000, 53), "forgotten after two refreshes without traffic")
}

func TestTopN(t *testing.T) {
	cfg := testConfig()
	cfg.Tick = cfg.FlushInterval // one tick per interval, so this tick keeps n
	cfg.MaxFlowsPerFlushInterval = 2
	a, rec := newTestAggregator(cfg)
	a.Add(flow(1, 1, 10))
	a.Add(flow(2, 2, 300))
	a.Add(flow(3, 3, 20))
	a.Add(flow(4, 4, 200))
	a.FlushAt(t0)
	got := rec.last()
	require.Len(t, got.flows, 2)
	assert.Equal(t, uint64(300), got.flows[0].Bytes)
	assert.Equal(t, uint64(200), got.flows[1].Bytes)
	assert.Equal(t, 2, got.stats.DroppedByTopN)
}

// Over one interval of ticks, top-N sends exactly n rows in total.
func TestTopNRowsPerInterval(t *testing.T) {
	for _, n := range []int64{1, 25, 30, 100, 1000} {
		f := newTopNFilter(n, 5*time.Minute, 10*time.Second)
		total := 0
		for i := range 30 {
			total += f.rowsFor(flushContext{flushTime: t0.Add(time.Duration(i) * 10 * time.Second), numFlushes: 1})
		}
		assert.Equal(t, int(n), total, "n=%d", n)
	}
	// Missed ticks are made up in the next flush.
	f := newTopNFilter(100, 5*time.Minute, 10*time.Second)
	assert.Equal(t, 4+4+4, f.rowsFor(flushContext{flushTime: t0.Add(20 * time.Second), numFlushes: 3}))
	// More missed ticks than the interval has never send more than n.
	assert.Equal(t, 100, f.rowsFor(flushContext{flushTime: t0.Add(20 * time.Second), numFlushes: 90}))
}

func TestStopFlushesEverything(t *testing.T) {
	cfg := testConfig()
	cfg.Jitter = true
	a, rec := newTestAggregator(cfg)
	a.Start()
	a.Add(flow(1, 2, 10))
	a.Add(flow(1, 2, 15))
	a.Stop(true)
	require.NotEmpty(t, rec.flushes)
	got := rec.last().flows
	require.Len(t, got, 1)
	assert.Equal(t, uint64(25), got[0].Bytes)
}
