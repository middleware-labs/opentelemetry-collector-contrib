// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Adapted from the Datadog Agent comp/netflow/flowaggregator (Apache License
// 2.0, Copyright 2022-present Datadog, Inc.). See NOTICE.

package flowagg // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"

import (
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

// Config sets how flows are merged. Zero values are not valid; the receiver
// fills in the defaults.
type Config struct {
	// FlushInterval is how often each flow key is sent: every record of a key
	// seen during one interval is merged into one.
	FlushInterval time.Duration
	// Tick is how often the aggregator looks for keys that are due.
	Tick time.Duration
	// FlowContextTTL is how long a key with no new traffic is remembered after
	// its last send, to keep its send time. Then it is forgotten.
	FlowContextTTL time.Duration
	// PortRollupThreshold is the number of different ports above which a port
	// is rolled up (see portRollupStore).
	PortRollupThreshold int
	PortRollupDisabled  bool
	// RollupTrackerRefresh is how often the port rollup forgets old ports.
	RollupTrackerRefresh time.Duration
	// MaxFlowsPerFlushInterval keeps only the N biggest flows per interval;
	// 0 keeps all.
	MaxFlowsPerFlushInterval int64
	// Jitter spreads the first send of a new key over the flush interval, so
	// keys first seen together are not all sent together. Tests turn it off.
	Jitter bool
	// OnNewKey, when set, is called with the first record of each new key,
	// outside the aggregator's lock. Reverse DNS uses it to start lookups
	// early, as the Datadog agent does.
	OnNewKey func(*Flow)
}

// FlushStats describes one flush, for the receiver's own telemetry.
type FlushStats struct {
	Flushed           int
	DroppedByTopN     int
	FlowContexts      int
	PortRollupCurrent int
	PortRollupNew     int
}

// flowContext is a key's state: its merged flow (nil when nothing arrived
// since the last send), its next send time and its last send time.
type flowContext struct {
	flow                *Flow
	nextFlush           time.Time
	lastSuccessfulFlush time.Time
}

// Aggregator merges flows per key and calls the flush callback with the flows
// due at each tick.
type Aggregator struct {
	cfg        Config
	portRollup *portRollupStore
	topN       *topNFilter
	onFlush    func(flushTime time.Time, flows []*Flow, stats FlushStats)
	now        func() time.Time

	mu    sync.Mutex
	flows map[key]flowContext

	received atomic.Uint64

	stop chan struct{}
	done chan struct{}
}

// New returns an aggregator. onFlush is called from the flush goroutine with
// the flows to send; it must not keep the slice after returning.
func New(cfg Config, onFlush func(flushTime time.Time, flows []*Flow, stats FlushStats)) *Aggregator {
	return &Aggregator{
		cfg:        cfg,
		portRollup: newPortRollupStore(cfg.PortRollupThreshold),
		topN:       newTopNFilter(cfg.MaxFlowsPerFlushInterval, cfg.FlushInterval, cfg.Tick),
		onFlush:    onFlush,
		now:        time.Now,
		flows:      make(map[key]flowContext),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
}

// Received returns the number of flow records added so far.
func (a *Aggregator) Received() uint64 { return a.received.Load() }

// Add merges one decoded flow. It is safe to call from several goroutines.
func (a *Aggregator) Add(f *Flow) {
	a.received.Add(1)

	if !a.cfg.PortRollupDisabled {
		srcPort, dstPort := uint16(f.SrcPort), uint16(f.DstPort)
		a.portRollup.add(f.SrcAddr, f.DstAddr, srcPort, dstPort)
		switch a.portRollup.isEphemeral(f.SrcAddr, f.DstAddr, srcPort, dstPort) {
		case ephemeralSourcePort:
			f.SrcPort = EphemeralPort
		case ephemeralDestPort:
			f.DstPort = EphemeralPort
		}
	}

	k := f.key()
	a.mu.Lock()
	ctx, ok := a.flows[k]
	switch {
	case !ok:
		a.flows[k] = flowContext{flow: f, nextFlush: a.firstFlush(a.now())}
	case ctx.flow == nil:
		// The key was sent before; keep its send time.
		ctx.flow = f
		a.flows[k] = ctx
	default:
		ctx.flow.merge(f)
	}
	a.mu.Unlock()
	if !ok && a.cfg.OnNewKey != nil {
		a.cfg.OnNewKey(f)
	}
}

// firstFlush picks a new key's first send time: a random time in the next
// flush interval, or now without jitter.
func (a *Aggregator) firstFlush(now time.Time) time.Time {
	if !a.cfg.Jitter {
		return now
	}
	return now.Add(time.Duration(rand.Int64N(int64(a.cfg.FlushInterval))))
}

// Start runs the flush loop until Stop.
func (a *Aggregator) Start() {
	go a.loop()
}

// Stop ends the flush loop. With flushAll, every flow still held is sent
// first, so a restart loses no traffic.
func (a *Aggregator) Stop(flushAll bool) {
	close(a.stop)
	<-a.done
	if flushAll {
		a.flushAll()
	}
}

func (a *Aggregator) loop() {
	defer close(a.done)
	tick := time.NewTicker(a.cfg.Tick)
	defer tick.Stop()
	refresh := time.NewTicker(a.cfg.RollupTrackerRefresh)
	defer refresh.Stop()

	var last time.Time
	for {
		select {
		case <-a.stop:
			return
		case t := <-tick.C:
			n := int64(1)
			if !last.IsZero() {
				// Count missed ticks, so top-N sends the right number of rows.
				n = max(1, int64((t.Sub(last)+time.Millisecond)/a.cfg.Tick))
			}
			last = t
			a.flush(flushContext{flushTime: t, numFlushes: n})
		case <-refresh.C:
			a.portRollup.refresh()
		}
	}
}

// flush sends the flows due at ctx.flushTime.
func (a *Aggregator) flush(ctx flushContext) {
	contexts, flows := a.due(ctx.flushTime)
	keep, drop := a.topN.filter(ctx, flows)
	cur, next := a.portRollup.size()
	a.onFlush(ctx.flushTime, keep, FlushStats{
		Flushed:           len(keep),
		DroppedByTopN:     len(drop),
		FlowContexts:      contexts,
		PortRollupCurrent: cur,
		PortRollupNew:     next,
	})
}

// FlushAt runs one flush at t, as one tick. For tests and tools.
func (a *Aggregator) FlushAt(t time.Time) {
	a.flush(flushContext{flushTime: t, numFlushes: 1})
}

// due takes the flows whose send time has come, schedules their next send one
// interval later, and forgets keys idle for longer than the TTL.
func (a *Aggregator) due(now time.Time) (int, []*Flow) {
	a.mu.Lock()
	defer a.mu.Unlock()

	contexts := len(a.flows)
	var out []*Flow
	for k, ctx := range a.flows {
		if ctx.flow == nil {
			if now.After(ctx.lastSuccessfulFlush.Add(a.cfg.FlowContextTTL)) {
				delete(a.flows, k)
				continue
			}
			// Keep the key's cadence while it is idle.
			if !ctx.nextFlush.After(now) {
				ctx.nextFlush = ctx.nextFlush.Add(a.cfg.FlushInterval)
				a.flows[k] = ctx
			}
			continue
		}
		if ctx.nextFlush.After(now) {
			continue
		}
		out = append(out, ctx.flow)
		ctx.flow = nil
		ctx.lastSuccessfulFlush = now
		ctx.nextFlush = ctx.nextFlush.Add(a.cfg.FlushInterval)
		// A long pause can leave the next send in the past; move it forward
		// so the key is not sent on every tick to catch up.
		for !ctx.nextFlush.After(now) {
			ctx.nextFlush = ctx.nextFlush.Add(a.cfg.FlushInterval)
		}
		a.flows[k] = ctx
	}
	return contexts, out
}

// flushAll sends every flow still held, whatever its send time.
func (a *Aggregator) flushAll() {
	a.mu.Lock()
	var out []*Flow
	for k, ctx := range a.flows {
		if ctx.flow != nil {
			out = append(out, ctx.flow)
		}
		delete(a.flows, k)
	}
	a.mu.Unlock()
	if len(out) > 0 {
		a.onFlush(a.now(), out, FlushStats{Flushed: len(out)})
	}
}
