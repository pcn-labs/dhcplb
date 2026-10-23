/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var t0 = time.Date(2026, 10, 7, 10, 0, 0, 0, time.UTC)

func testBackend(ip string, port int) *DHCPServer {
	return NewDHCPServer(ip, net.ParseIP(ip), port)
}

func rep(ip string, port int, up bool, at time.Time) HealthReport {
	return HealthReport{Address: net.ParseIP(ip), Port: port, Up: up, ObservedAt: at}
}

// markDown marks s down with a report old enough that any test report beats it.
func markDown(b *BackendState, s *DHCPServer) {
	b.Report(HealthReport{Address: s.Address, Port: s.Port, ObservedAt: time.Unix(1, 0)})
}

// A nil *BackendState is what an algorithm sees before anything is attached,
// including in every selection test. It must read "everything up".
func TestBackendStateNilIsAllUp(t *testing.T) {
	var b *BackendState
	s := testBackend("10.0.0.1", 67)
	assert.True(t, b.Up(s))
	list := []*DHCPServer{s}
	assert.Equal(t, list, b.upOnly(list))
	assert.Empty(t, b.Entries())
}

func TestBackendStateDefaultsUp(t *testing.T) {
	assert.True(t, NewBackendState().Up(testBackend("10.0.0.1", 67)))
}

func TestBackendStateNewerReportWins(t *testing.T) {
	b := NewBackendState()
	s := testBackend("10.0.0.1", 67)
	assert.Equal(t, ReportApplied, first(b.Report(rep("10.0.0.1", 67, false, t0))))
	assert.False(t, b.Up(s))
	assert.Equal(t, ReportApplied, first(b.Report(rep("10.0.0.1", 67, true, t0.Add(time.Second)))))
	assert.True(t, b.Up(s))
}

func TestBackendStateOlderReportIsStale(t *testing.T) {
	b := NewBackendState()
	b.Report(rep("10.0.0.1", 67, false, t0))
	assert.Equal(t, ReportStale, first(b.Report(rep("10.0.0.1", 67, true, t0.Add(-time.Second)))))
	assert.False(t, b.Up(testBackend("10.0.0.1", 67)))
}

// Equal times go to down, so every relay ends on the same answer whatever order
// the two paths deliver in.
func TestBackendStateTieGoesToDown(t *testing.T) {
	upFirst := NewBackendState()
	upFirst.Report(rep("10.0.0.1", 67, true, t0))
	assert.Equal(t, ReportApplied, first(upFirst.Report(rep("10.0.0.1", 67, false, t0))))

	downFirst := NewBackendState()
	downFirst.Report(rep("10.0.0.1", 67, false, t0))
	assert.Equal(t, ReportStale, first(downFirst.Report(rep("10.0.0.1", 67, true, t0))))

	s := testBackend("10.0.0.1", 67)
	assert.False(t, upFirst.Up(s))
	assert.False(t, downFirst.Up(s))
}

// Sourcers rebuild *DHCPServer values on every refresh, so state follows the
// address and port, not the pointer.
func TestBackendStateKeyedByAddressAndPort(t *testing.T) {
	b := NewBackendState()
	b.Report(rep("10.0.0.1", 67, false, t0))
	assert.False(t, b.Up(testBackend("10.0.0.1", 67)))
	assert.True(t, b.Up(testBackend("10.0.0.1", 6767)))
}

func TestBackendStateKeyIgnoresIPForm(t *testing.T) {
	b := NewBackendState()
	b.Report(HealthReport{Address: net.IP{10, 0, 0, 1}, Port: 67, ObservedAt: t0})
	assert.Equal(t, ReportApplied, first(b.Report(
		HealthReport{Address: net.ParseIP("::ffff:10.0.0.1"), Port: 67, Up: true, ObservedAt: t0.Add(time.Second)})))
	assert.Len(t, b.Entries(), 1)
}

func TestBackendStateUpOnlyKeepsOrder(t *testing.T) {
	b := NewBackendState()
	a, down, c := testBackend("10.0.0.1", 67), testBackend("10.0.0.2", 67), testBackend("10.0.0.3", 67)
	b.Report(rep("10.0.0.3", 67, true, t0)) // an up entry must not filter
	markDown(b, down)
	assert.Equal(t, []*DHCPServer{a, c}, b.upOnly([]*DHCPServer{a, down, c}))
}

func TestBackendStateEntriesSorted(t *testing.T) {
	b := NewBackendState()
	b.Report(rep("10.0.0.2", 67, false, t0))
	b.Report(rep("10.0.0.1", 67, true, t0))
	got := b.Entries()
	require.Len(t, got, 2)
	assert.Equal(t, BackendHealth{Address: "10.0.0.1", Port: 67, Up: true, ObservedAt: t0}, got[0])
	assert.Equal(t, "10.0.0.2:67", got[1].Key())
}

func TestAttachRuntimeIgnoresOtherAlgorithms(t *testing.T) {
	// modulo does not implement backendAware; attaching must be a no-op.
	attachRuntime(new(modulo), NewBackendState(), nil)
}

// first drops Report's flip result where only the outcome matters.
func first(res ReportResult, _ bool) ReportResult { return res }

// A flip is what the state file is saved on: down from up (or from no entry),
// and up from down. A newer report with the same state is not a flip.
func TestBackendStateReportsFlips(t *testing.T) {
	b := NewBackendState()
	_, flipped := b.Report(rep("10.0.0.1", 67, true, t0))
	assert.False(t, flipped, "up for an unknown backend is not a flip: absent already reads up")
	_, flipped = b.Report(rep("10.0.0.1", 67, false, t0.Add(time.Second)))
	assert.True(t, flipped)
	_, flipped = b.Report(rep("10.0.0.1", 67, false, t0.Add(2*time.Second)))
	assert.False(t, flipped, "a refreshed down is not a flip")
	res, flipped := b.Report(rep("10.0.0.1", 67, true, t0))
	assert.Equal(t, ReportStale, res)
	assert.False(t, flipped, "a stale report flips nothing")
	_, flipped = b.Report(rep("10.0.0.1", 67, true, t0.Add(3*time.Second)))
	assert.True(t, flipped)
}

func TestBackendStateRestore(t *testing.T) {
	b := NewBackendState()
	b.Restore([]BackendHealth{
		{Address: "10.0.0.1", Port: 67, Up: false, ObservedAt: t0},
		{Address: "10.0.0.2", Port: 67, Up: true, ObservedAt: t0},
	})
	assert.False(t, b.Up(testBackend("10.0.0.1", 67)))
	assert.Len(t, b.Entries(), 2)
	// Restored entries take part in ordering like any other.
	res, _ := b.Report(rep("10.0.0.1", 67, true, t0.Add(-time.Second)))
	assert.Equal(t, ReportStale, res)
}
