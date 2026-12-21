// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Adapted from the Datadog Agent comp/netflow/topn (Apache License 2.0,
// Copyright 2025-present Datadog, Inc.). See NOTICE.

package flowagg // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"

import (
	"cmp"
	"slices"
	"time"
)

// flushContext describes one tick of the flush loop.
type flushContext struct {
	flushTime time.Time
	// numFlushes is how many ticks this flush stands for: more than 1 when
	// ticks were missed, for example after a long pause.
	numFlushes int64
}

// topNFilter keeps the n biggest flows (by bytes) per flush interval. A flush
// interval has several ticks, each sending the flows that are due, so n is
// spread over the ticks: each tick keeps k = n / ticks flows and the first
// n % ticks ticks keep one more, so at most n flows are sent per interval.
// Example: n = 100 and 30 ticks (5 min / 10 s) gives 4 flows on the first 10
// ticks and 3 on the other 20.
type topNFilter struct {
	n                       int64
	flushInterval           time.Duration
	tick                    time.Duration
	k                       int64
	flushesPerPeriod        int64
	numFlushesWithExtraRows int64
}

func newTopNFilter(n int64, flushInterval, tick time.Duration) *topNFilter {
	if n <= 0 {
		return nil
	}
	flushesPerPeriod := max(int64(flushInterval/tick), 1)
	return &topNFilter{
		n:                       n,
		flushInterval:           flushInterval,
		tick:                    tick,
		k:                       n / flushesPerPeriod,
		flushesPerPeriod:        flushesPerPeriod,
		numFlushesWithExtraRows: n % flushesPerPeriod,
	}
}

// filter returns the flows to send and the ones dropped. A nil filter keeps
// everything.
func (t *topNFilter) filter(ctx flushContext, flows []*Flow) (keep, drop []*Flow) {
	if t == nil {
		return flows, nil
	}
	// A limit of 0 drops everything: with n smaller than the number of ticks,
	// some ticks send nothing. (The Datadog agent sends everything there.)
	limit := t.rowsFor(ctx)
	if len(flows) <= limit {
		return flows, nil
	}
	slices.SortFunc(flows, func(a, b *Flow) int { return cmp.Compare(b.Bytes, a.Bytes) })
	return flows[:limit], flows[limit:]
}

// rowsFor returns how many flows this flush may send.
func (t *topNFilter) rowsFor(ctx flushContext) int {
	// Position of this tick in the flush interval, in [0, flushesPerPeriod).
	normalized := ctx.flushTime.UnixNano() % int64(t.flushInterval)
	index := min(normalized/int64(t.tick), t.flushesPerPeriod-1)

	type interval struct{ start, end int64 }
	var intervals []interval
	earliest := index + 1 - ctx.numFlushes
	if earliest < 0 {
		// The missed ticks wrap around the start of the interval.
		intervals = append(intervals,
			interval{0, index},
			interval{max(earliest+t.flushesPerPeriod, index+1), t.flushesPerPeriod - 1})
	} else {
		intervals = append(intervals, interval{earliest, index})
	}

	rows := int64(0)
	for _, iv := range intervals {
		if iv.start > iv.end {
			continue
		}
		rows += t.k * (1 + iv.end - iv.start)
		if t.numFlushesWithExtraRows-1 >= iv.start {
			end := min(t.numFlushesWithExtraRows-1, iv.end)
			rows += end - iv.start + 1
		}
	}
	return int(rows)
}
