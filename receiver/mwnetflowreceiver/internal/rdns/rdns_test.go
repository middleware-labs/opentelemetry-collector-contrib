// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package rdns

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDNS struct {
	mu    sync.Mutex
	names map[string]string
	errs  map[string]error
	calls atomic.Int64
}

func (f *fakeDNS) lookup(_ context.Context, addr string) ([]string, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.errs[addr]; ok {
		return nil, err
	}
	if n, ok := f.names[addr]; ok {
		return []string{n}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: addr, IsNotFound: true}
}

func newResolver(t *testing.T, dns *fakeDNS, now func() time.Time) *Resolver {
	t.Helper()
	r := New(Config{Lookup: dns.lookup, Now: now, Workers: 2})
	r.Start()
	t.Cleanup(r.Stop)
	return r
}

func addr(s string) netip.Addr { return netip.MustParseAddr(s) }

func TestResolvesPrivateAddressesInBackground(t *testing.T) {
	dns := &fakeDNS{names: map[string]string{"10.0.0.1": "db-1.corp.local."}}
	r := newResolver(t, dns, time.Now)

	assert.Empty(t, r.Hostname(addr("10.0.0.1")), "first call queues a lookup and does not wait")
	require.Eventually(t, func() bool { return r.Hostname(addr("10.0.0.1")) != "" }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, "db-1.corp.local", r.Hostname(addr("10.0.0.1")), "the trailing dot is removed")

	for range 10 {
		r.Hostname(addr("10.0.0.1"))
	}
	assert.Equal(t, int64(1), dns.calls.Load(), "cached")
}

func TestPublicAddressesAreNotLookedUp(t *testing.T) {
	dns := &fakeDNS{names: map[string]string{"8.8.8.8": "dns.google."}}
	r := newResolver(t, dns, time.Now)
	r.Prefetch(addr("8.8.8.8"), addr("2001:4860:4860::8888"), netip.Addr{})
	assert.Empty(t, r.Hostname(addr("8.8.8.8")))
	time.Sleep(20 * time.Millisecond)
	assert.Zero(t, dns.calls.Load())
	assert.Zero(t, r.Size())
}

func TestNotFoundIsCachedForTheTTL(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	dns := &fakeDNS{}
	r := newResolver(t, dns, clock)

	r.Hostname(addr("192.168.1.9"))
	require.Eventually(t, func() bool { l, _, _, _ := r.Counts(); return l == 1 }, 5*time.Second, 5*time.Millisecond)
	waitIdle(t, r, addr("192.168.1.9"))

	mu.Lock()
	now = now.Add(23 * time.Hour)
	mu.Unlock()
	r.Hostname(addr("192.168.1.9"))
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, int64(1), dns.calls.Load(), "a no-PTR answer is kept for 24 h")

	mu.Lock()
	now = now.Add(2 * time.Hour)
	mu.Unlock()
	r.Hostname(addr("192.168.1.9"))
	require.Eventually(t, func() bool { return dns.calls.Load() == 2 }, 5*time.Second, 5*time.Millisecond, "looked up again after the TTL")
}

func TestFailureRetriedSoonerAndKeepsOldName(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	dns := &fakeDNS{names: map[string]string{"10.1.1.1": "app.local"}}
	r := newResolver(t, dns, clock)

	r.Hostname(addr("10.1.1.1"))
	require.Eventually(t, func() bool { return r.Hostname(addr("10.1.1.1")) == "app.local" }, 5*time.Second, 5*time.Millisecond)

	// The entry expires and the refresh fails: the old name is kept, and the
	// next try is after failedTTL, not 24 h.
	dns.mu.Lock()
	dns.errs = map[string]error{"10.1.1.1": errors.New("i/o timeout")}
	dns.mu.Unlock()
	mu.Lock()
	now = now.Add(25 * time.Hour)
	mu.Unlock()
	assert.Equal(t, "app.local", r.Hostname(addr("10.1.1.1")), "stale name while refreshing")
	require.Eventually(t, func() bool { _, _, f, _ := r.Counts(); return f == 1 }, 5*time.Second, 5*time.Millisecond)
	waitIdle(t, r, addr("10.1.1.1"))
	assert.Equal(t, "app.local", r.Hostname(addr("10.1.1.1")))

	mu.Lock()
	now = now.Add(failedTTL + time.Second)
	mu.Unlock()
	r.Hostname(addr("10.1.1.1"))
	require.Eventually(t, func() bool { return dns.calls.Load() == 3 }, 5*time.Second, 5*time.Millisecond)
}

func TestQueueFullDropsWithoutBlocking(t *testing.T) {
	block := make(chan struct{})
	r := New(Config{Workers: 1, QueueSize: 1, Lookup: func(ctx context.Context, _ string) ([]string, error) {
		select {
		case <-block:
		case <-ctx.Done():
		}
		return nil, nil
	}})
	r.Start()
	defer func() { close(block); r.Stop() }()

	done := make(chan struct{})
	go func() {
		for i := range 50 {
			r.Hostname(netip.AddrFrom4([4]byte{10, 0, 1, byte(i)}))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Hostname blocked on a full queue")
	}
	_, _, _, dropped := r.Counts()
	assert.Positive(t, dropped)
}

func TestMaxCacheSize(t *testing.T) {
	dns := &fakeDNS{}
	r := New(Config{Lookup: dns.lookup, MaxCacheSize: 3})
	for i := range 10 {
		r.Hostname(netip.AddrFrom4([4]byte{10, 0, 2, byte(i)}))
	}
	assert.Equal(t, 3, r.Size())
}

// waitIdle waits until a lookup for a is no longer pending.
func waitIdle(t *testing.T, r *Resolver, a netip.Addr) {
	t.Helper()
	require.Eventually(t, func() bool {
		r.mu.RLock()
		defer r.mu.RUnlock()
		return !r.cache[a].pending
	}, 5*time.Second, 5*time.Millisecond)
}
