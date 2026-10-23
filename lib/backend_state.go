/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ReportResult is what became of one health report.
type ReportResult string

// Report outcomes, also the "result" label of
// dhcplb_backend_health_reports_total.
const (
	ReportApplied ReportResult = "applied" // became the backend's state
	ReportStale   ReportResult = "stale"   // older than the state held, or a tie that is not a down
	ReportIgnored ReportResult = "ignored" // an address of the other family; never reaches BackendState
)

// HealthReport is one verdict from the health platform on one backend.
type HealthReport struct {
	Address    net.IP
	Port       int
	Up         bool
	ObservedAt time.Time
}

// BackendHealth is one held entry, as listed by Entries.
type BackendHealth struct {
	Address    string
	Port       int
	Up         bool
	ObservedAt time.Time
}

// Key is the backend's ip:port, as used for ordering and metric labels.
func (h BackendHealth) Key() string {
	return net.JoinHostPort(h.Address, strconv.Itoa(h.Port))
}

type healthEntry struct {
	up         bool
	observedAt time.Time
}

// BackendState is the relay's view of each backend's DHCP service, fed by the
// health sidecar through the HTTP intake and restored from the state file at
// startup.
//
// The report with the latest observed_at wins; on equal times down wins. A
// backend nobody has reported on is up, and nothing expires: a verdict holds
// until a newer one replaces it.
//
// Entries are keyed by address and port rather than by *DHCPServer, because
// sourcers rebuild those values on every refresh. A nil *BackendState reports
// every backend up.
type BackendState struct {
	mu      sync.RWMutex
	entries map[serverKey]healthEntry
}

// NewBackendState returns a state in which every backend is up.
func NewBackendState() *BackendState {
	return &BackendState{entries: make(map[serverKey]healthEntry)}
}

func keyOf(s *DHCPServer) serverKey {
	return serverKey{Address: s.Address.String(), Port: s.Port}
}

func reportKey(r HealthReport) serverKey {
	return serverKey{Address: r.Address.String(), Port: r.Port}
}

// Report applies r if it is newer than the state held for its backend, and
// says whether the backend's up/down state flipped -- the event the state file
// is saved on. A backend with no entry reads up, so up for it is not a flip.
func (b *BackendState) Report(r HealthReport) (ReportResult, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := reportKey(r)
	cur, ok := b.entries[k]
	if ok {
		if r.ObservedAt.Before(cur.observedAt) {
			return ReportStale, false
		}
		if r.ObservedAt.Equal(cur.observedAt) && (r.Up || !cur.up) {
			return ReportStale, false
		}
	}
	wasUp := !ok || cur.up
	b.entries[k] = healthEntry{up: r.Up, observedAt: r.ObservedAt}
	return ReportApplied, wasUp != r.Up
}

// Restore installs saved entries, replacing whatever is held. It runs once at
// startup, before any report or packet.
func (b *BackendState) Restore(entries []BackendHealth) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.entries = make(map[serverKey]healthEntry, len(entries))
	for _, e := range entries {
		b.entries[serverKey{Address: e.Address, Port: e.Port}] = healthEntry{up: e.Up, observedAt: e.ObservedAt}
	}
}

// Up reports whether s may be chosen: false only when it is marked down.
func (b *BackendState) Up(s *DHCPServer) bool {
	if b == nil {
		return true
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	e, ok := b.entries[keyOf(s)]
	return !ok || e.up
}

// Entries lists every held entry, sorted by ip:port.
func (b *BackendState) Entries() []BackendHealth {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]BackendHealth, 0, len(b.entries))
	for k, e := range b.entries {
		out = append(out, BackendHealth{
			Address: k.Address, Port: k.Port, Up: e.up, ObservedAt: e.observedAt,
		})
	}
	slices.SortFunc(out, func(x, y BackendHealth) int { return strings.Compare(x.Key(), y.Key()) })
	return out
}

// upOnly returns the members of list that are not marked down, in list order.
// With none of them down it returns list itself, so the common case allocates
// nothing.
func (b *BackendState) upOnly(list []*DHCPServer) []*DHCPServer {
	if b == nil {
		return list
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	down := func(s *DHCPServer) bool {
		e, ok := b.entries[keyOf(s)]
		return ok && !e.up
	}
	first := slices.IndexFunc(list, down)
	if first < 0 {
		return list
	}
	out := make([]*DHCPServer, 0, len(list)-1)
	out = append(out, list[:first]...)
	for _, s := range list[first+1:] {
		if !down(s) {
			out = append(out, s)
		}
	}
	return out
}

// allDown reports whether list is non-empty and every member is marked down.
func (b *BackendState) allDown(list []*DHCPServer) bool {
	return b != nil && len(list) > 0 && len(b.upOnly(list)) == 0
}

// backendAware is implemented by algorithms that consult process-lifetime
// state. A config reload builds a fresh algorithm, so the Server hands the same
// state to each one; algorithms that do not implement this are unaffected.
type backendAware interface {
	attach(backends *BackendState, metrics *SelectionMetrics)
}

// attachRuntime gives algo the backend state and selection counters if it
// wants them.
func attachRuntime(algo DHCPBalancingAlgorithm, backends *BackendState, metrics *SelectionMetrics) {
	if a, ok := algo.(backendAware); ok {
		a.attach(backends, metrics)
	}
}
