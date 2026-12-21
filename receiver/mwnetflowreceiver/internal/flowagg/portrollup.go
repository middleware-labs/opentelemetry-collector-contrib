// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

// Adapted from the Datadog Agent comp/netflow/portrollup (Apache License 2.0,
// Copyright 2022-present Datadog, Inc.). See NOTICE.

package flowagg // import "github.com/open-telemetry/opentelemetry-collector-contrib/receiver/mwnetflowreceiver/internal/flowagg"

import (
	"net/netip"
	"slices"
	"sync"
)

// ephemeralStatus tells which side of a flow uses ephemeral ports.
type ephemeralStatus int8

const (
	noEphemeralPort ephemeralStatus = iota
	ephemeralSourcePort
	ephemeralDestPort
)

type endpointType int8

const (
	sourceEndpoint endpointType = iota
	destinationEndpoint
)

// storeKey is (source address, destination address, side, port). For the
// source side it lists the destination ports seen from that source port, and
// the other way round.
type storeKey struct {
	src      netip.Addr
	dst      netip.Addr
	endpoint endpointType
	port     uint16
}

// portRollupStore decides when a port is ephemeral: when one side of an
// address pair has been seen with at least threshold different ports of the
// other side, the other side's port is rolled up to EphemeralPort.
//
// Example with threshold 10: a client 10.0.0.1 opens 10 connections to
// 10.0.0.2:443 from ports 50001..50010. The key (10.0.0.1, 10.0.0.2, dest, 443)
// then lists 10 source ports, so the source port is ephemeral and the 10 flows
// merge into one: 10.0.0.1:* -> 10.0.0.2:443.
//
// Two stores are kept so ports that are no longer seen are forgotten: adds go
// to both, lookups read only cur, and refresh swaps new into cur. A port is
// therefore remembered for between one and two refresh intervals.
type portRollupStore struct {
	threshold int

	mu       sync.RWMutex
	curStore map[storeKey][]uint16
	newStore map[storeKey][]uint16
}

func newPortRollupStore(threshold int) *portRollupStore {
	return &portRollupStore{
		threshold: threshold,
		curStore:  make(map[storeKey][]uint16),
		newStore:  make(map[storeKey][]uint16),
	}
}

// add records the ports of one flow.
func (s *portRollupStore) add(src, dst netip.Addr, srcPort, dstPort uint16) {
	srcToDest := storeKey{src, dst, sourceEndpoint, srcPort}
	destToSrc := storeKey{src, dst, destinationEndpoint, dstPort}

	s.addToStore(s.curStore, srcToDest, destToSrc, src, dst, srcPort, dstPort, noEphemeralPort)
	// Passing the cur status avoids writing to the new store a port that is
	// already known to be ephemeral.
	s.addToStore(s.newStore, srcToDest, destToSrc, src, dst, srcPort, dstPort, s.isEphemeralFromKeys(srcToDest, destToSrc))
}

func (s *portRollupStore) addToStore(store map[storeKey][]uint16, srcToDest, destToSrc storeKey, src, dst netip.Addr, srcPort, dstPort uint16, curStatus ephemeralStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sourceToDestPorts := len(store[srcToDest])
	destToSourcePorts := len(store[destToSrc])

	// Either side is already ephemeral.
	if sourceToDestPorts >= s.threshold || destToSourcePorts >= s.threshold {
		return
	}
	if destToSourcePorts+1 < s.threshold && curStatus != ephemeralSourcePort {
		store[srcToDest] = appendPort(store[srcToDest], dstPort)
	}
	// Once the destination port is ephemeral, the per-destination-port entries
	// are not needed any more.
	if len(store[srcToDest]) >= s.threshold {
		for _, port := range store[srcToDest] {
			delete(store, storeKey{src, dst, destinationEndpoint, port})
		}
	}

	if sourceToDestPorts+1 < s.threshold && curStatus != ephemeralDestPort {
		store[destToSrc] = appendPort(store[destToSrc], srcPort)
	}
	if len(store[destToSrc]) >= s.threshold {
		for _, port := range store[destToSrc] {
			delete(store, storeKey{src, dst, sourceEndpoint, port})
		}
	}
}

// isEphemeral tells which side of the flow, if any, uses ephemeral ports.
func (s *portRollupStore) isEphemeral(src, dst netip.Addr, srcPort, dstPort uint16) ephemeralStatus {
	return s.isEphemeralFromKeys(
		storeKey{src, dst, sourceEndpoint, srcPort},
		storeKey{src, dst, destinationEndpoint, dstPort},
	)
}

func (s *portRollupStore) isEphemeralFromKeys(srcToDest, destToSrc storeKey) ephemeralStatus {
	s.mu.RLock()
	sourceToDestPortCount := len(s.curStore[srcToDest])
	destToSourcePortCount := len(s.curStore[destToSrc])
	s.mu.RUnlock()

	if max(sourceToDestPortCount, destToSourcePortCount) < s.threshold {
		return noEphemeralPort
	}
	// Only one side is rolled up: both sides ephemeral is not expected.
	if destToSourcePortCount > sourceToDestPortCount {
		return ephemeralSourcePort
	}
	return ephemeralDestPort
}

// refresh makes the new store current and starts an empty new store.
func (s *portRollupStore) refresh() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.curStore = s.newStore
	s.newStore = make(map[storeKey][]uint16)
}

func (s *portRollupStore) size() (cur, next int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.curStore), len(s.newStore)
}

func appendPort(ports []uint16, port uint16) []uint16 {
	if slices.Contains(ports, port) {
		return ports
	}
	return append(ports, port)
}
