// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Package rdns resolves private IP addresses to hostnames in the background,
// for flow enrichment. It follows the Datadog agent's rdnsquerier: only
// private addresses are looked up (only the local network's DNS can answer for
// them; public ones are left to the backend), results are cached for a day,
// and lookups are rate limited so a flood of new addresses cannot flood the
// DNS server.
//
// Lookups never block the caller: Hostname returns what is cached and queues
// a lookup on a miss. A flow first seen at 10:00:00 is sent at its first flush
// (up to one flush interval later), by when the lookup has usually finished.
package rdns // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/rdns"

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The Datadog agent's defaults (comp/rdnsquerier/impl/config.go).
const (
	DefaultWorkers      = 10
	DefaultQueueSize    = 5000
	DefaultCacheTTL     = 24 * time.Hour
	DefaultMaxCacheSize = 1_000_000
	DefaultRatePerSec   = 1000

	// failedTTL is how long a failed lookup (timeout, server error) is
	// remembered before it is tried again. A "not found" answer is a real
	// answer and is kept for the full TTL.
	failedTTL     = 5 * time.Minute
	lookupTimeout = 5 * time.Second
)

// LookupFunc resolves an address; net.DefaultResolver.LookupAddr fits.
type LookupFunc func(ctx context.Context, addr string) ([]string, error)

// Config sets the resolver up. Zero values take the defaults.
type Config struct {
	Workers      int
	QueueSize    int
	CacheTTL     time.Duration
	MaxCacheSize int
	RatePerSec   int
	Lookup       LookupFunc
	Now          func() time.Time
}

type entry struct {
	hostname string
	expires  time.Time
	pending  bool
}

// Resolver resolves private addresses in the background and caches them.
type Resolver struct {
	cfg   Config
	queue chan netip.Addr

	mu    sync.RWMutex
	cache map[netip.Addr]entry

	lookups, resolved, failed, queueDropped atomic.Int64

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// New returns a resolver; call Start to run its workers.
func New(cfg Config) *Resolver {
	if cfg.Workers <= 0 {
		cfg.Workers = DefaultWorkers
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = DefaultQueueSize
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = DefaultCacheTTL
	}
	if cfg.MaxCacheSize <= 0 {
		cfg.MaxCacheSize = DefaultMaxCacheSize
	}
	if cfg.RatePerSec <= 0 {
		cfg.RatePerSec = DefaultRatePerSec
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Resolver{
		cfg:   cfg,
		queue: make(chan netip.Addr, cfg.QueueSize),
		cache: make(map[netip.Addr]entry),
	}
}

// Start runs the lookup workers and the cache cleaner.
func (r *Resolver) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel

	// One token per lookup, refilled at RatePerSec, burst of one second.
	tokens := make(chan struct{}, r.cfg.RatePerSec)
	for range r.cfg.RatePerSec {
		tokens <- struct{}{}
	}
	r.wg.Go(func() {
		t := time.NewTicker(time.Second / time.Duration(r.cfg.RatePerSec))
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				select {
				case tokens <- struct{}{}:
				default:
				}
			}
		}
	})
	for range r.cfg.Workers {
		r.wg.Go(func() { r.work(ctx, tokens) })
	}
	r.wg.Go(func() { r.cleanLoop(ctx) })
}

// Stop ends the workers. Queued lookups are dropped.
func (r *Resolver) Stop() {
	if r.cancel != nil {
		r.cancel()
	}
	r.wg.Wait()
}

// Prefetch queues lookups for addresses not cached yet, without waiting.
func (r *Resolver) Prefetch(addrs ...netip.Addr) {
	for _, a := range addrs {
		r.Hostname(a)
	}
}

// Hostname returns the cached hostname of a private address, or "" when it is
// not known (yet). On a miss or an expired entry it queues a lookup; an
// expired hostname is still returned until the new answer arrives.
func (r *Resolver) Hostname(a netip.Addr) string {
	if !a.IsValid() || !a.IsPrivate() {
		return ""
	}
	now := r.cfg.Now()
	r.mu.RLock()
	e, ok := r.cache[a]
	r.mu.RUnlock()
	if ok && (e.pending || now.Before(e.expires)) {
		return e.hostname
	}

	r.mu.Lock()
	e, ok = r.cache[a]
	if ok && (e.pending || now.Before(e.expires)) {
		r.mu.Unlock()
		return e.hostname
	}
	if !ok && len(r.cache) >= r.cfg.MaxCacheSize {
		r.mu.Unlock()
		return ""
	}
	e.pending = true
	r.cache[a] = e
	r.mu.Unlock()

	select {
	case r.queue <- a:
	default:
		// Queue full: forget the pending mark so a later call retries.
		r.mu.Lock()
		if cur, ok := r.cache[a]; ok && cur.pending {
			if cur.hostname == "" && cur.expires.IsZero() {
				delete(r.cache, a)
			} else {
				cur.pending = false
				r.cache[a] = cur
			}
		}
		r.mu.Unlock()
		r.queueDropped.Add(1)
	}
	return e.hostname
}

func (r *Resolver) work(ctx context.Context, tokens <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case a := <-r.queue:
			select {
			case <-ctx.Done():
				return
			case <-tokens:
			}
			r.resolve(ctx, a)
		}
	}
}

func (r *Resolver) resolve(ctx context.Context, a netip.Addr) {
	lctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	names, err := r.cfg.Lookup(lctx, a.String())
	cancel()

	hostname, ttl := "", r.cfg.CacheTTL
	switch {
	case err == nil && len(names) > 0:
		hostname = strings.TrimSuffix(names[0], ".")
		r.lookups.Add(1)
		r.resolved.Add(1)
	case err == nil || isNotFound(err):
		r.lookups.Add(1)
	default:
		ttl = failedTTL
		r.lookups.Add(1)
		r.failed.Add(1)
	}

	r.mu.Lock()
	prev := r.cache[a]
	if hostname == "" && ttl == failedTTL {
		// Keep a previously known name through a failed refresh.
		hostname = prev.hostname
	}
	r.cache[a] = entry{hostname: hostname, expires: r.cfg.Now().Add(ttl)}
	r.mu.Unlock()
}

// cleanLoop drops expired entries, so the cache does not keep addresses that
// are not seen any more.
func (r *Resolver) cleanLoop(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.clean()
		}
	}
}

func (r *Resolver) clean() {
	now := r.cfg.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for a, e := range r.cache {
		if !e.pending && now.After(e.expires) {
			delete(r.cache, a)
		}
	}
}

// Size returns the number of cached addresses.
func (r *Resolver) Size() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.cache)
}

// Counts returns how many lookups ran, resolved and failed, and how many were
// dropped because the queue was full.
func (r *Resolver) Counts() (lookups, resolved, failed, queueDropped int64) {
	return r.lookups.Load(), r.resolved.Load(), r.failed.Load(), r.queueDropped.Load()
}

// isNotFound tells a "no such host" answer (a real answer: the address has no
// PTR record) from a failure such as a timeout.
func isNotFound(err error) bool {
	var dnsErr *net.DNSError
	return errors.As(err, &dnsErr) && dnsErr.IsNotFound
}
