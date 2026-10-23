/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"net"
	"sync/atomic"
	"testing"

	dhcplb "github.com/meta/dhcplb/lib"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

// buildSnapshot returns a snapshot built from a delta, for wiring into a view.
func buildSnapshot(t *testing.T, d Delta) *Snapshot {
	t.Helper()
	snap, err := newRebuildIndex(4).Reset(d)
	require.NoError(t, err)
	return snap
}

func TestSourcerServesPoolsAndTiers(t *testing.T) {
	snap := buildSnapshot(t, Delta{
		Servers: []Server{
			{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable},
			{ID: 2, Host: "10.0.0.2", Family: 4, Pool: PoolRC},
			{ID: 3, Host: "10.0.0.3", Family: 4},
		},
		Tiers:   []Tier{{ID: 10, Name: "edge", Family: 4}},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 3}},
		Version: 1,
	})
	src := newSourcer(func() *Snapshot { return snap })

	stable, err := src.GetStableServers()
	require.NoError(t, err)
	require.Len(t, stable, 1)

	rc, err := src.GetRCServers()
	require.NoError(t, err)
	require.Len(t, rc, 1)

	tier, err := src.GetServersFromTier("edge")
	require.NoError(t, err)
	require.Len(t, tier, 1)
	require.Equal(t, "10.0.0.3", tier[0].Hostname)
}

// An unknown tier must error rather than return an empty list: the request path
// treats an error as "drop this packet", which is the documented behaviour, while
// an empty list would look like a successful lookup.
func TestSourcerUnknownTierErrors(t *testing.T) {
	snap := buildSnapshot(t, Delta{Version: 1})
	src := newSourcer(func() *Snapshot { return snap })

	_, err := src.GetServersFromTier("absent")
	require.Error(t, err)
	require.Contains(t, err.Error(), "not found")
}

func TestSourcerEmptyTierErrors(t *testing.T) {
	// Reach past the index, which would normally never publish an empty tier, to
	// assert the sourcer defends itself anyway.
	snap := &Snapshot{
		Tiers: map[string]dhcplb.TierInfo{"edge": {}},
		Rules: nil,
	}
	src := newSourcer(func() *Snapshot { return snap })

	_, err := src.GetServersFromTier("edge")
	require.Error(t, err)
	require.Contains(t, err.Error(), "no live members")
}

// Before the first sync there is no snapshot at all. Every lookup must report an
// error rather than panicking or silently returning nothing.
func TestSourcerBeforeFirstSnapshot(t *testing.T) {
	src := newSourcer(func() *Snapshot { return nil })

	_, err := src.GetStableServers()
	require.Error(t, err)
	_, err = src.GetRCServers()
	require.Error(t, err)
	_, err = src.GetServersFromTier("edge")
	require.Error(t, err)
	_, err = src.ListTiers()
	require.Error(t, err)
}

// ListTiers is what the backend status enumerates tiers through: every live
// tier with its members, and nothing for a tombstoned one.
func TestSourcerListsLiveTiers(t *testing.T) {
	snap := buildSnapshot(t, Delta{
		Servers: []Server{{ID: 3, Host: "10.0.0.3", Family: 4}},
		Tiers: []Tier{
			{ID: 10, Name: "edge", Family: 4},
			{ID: 11, Name: "gone", Family: 4, Deleted: true},
		},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 3}},
		Version: 1,
	})
	src := newSourcer(func() *Snapshot { return snap })

	tiers, err := src.ListTiers()
	require.NoError(t, err)
	require.Contains(t, tiers, "edge")
	require.Len(t, tiers["edge"].Servers, 1)
	require.NotContains(t, tiers, "gone")
}

// The view must observe a republished snapshot without being rebuilt, which is
// what lets the store update routing without touching Config.
func TestOverrideViewFollowsRepublish(t *testing.T) {
	var published atomic.Pointer[Snapshot]
	view := &overrideView{current: func() *Snapshot { return published.Load() }}

	// Before anything is published.
	require.Equal(t, 0, view.Len())
	_, ok := view.MatchAll(net.ParseIP("10.1.2.5"), func(dhcplb.SubnetOverride) bool { return true })
	require.False(t, ok)

	published.Store(buildSnapshot(t, Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9"}},
		Version: 2,
	}))
	require.Equal(t, 1, view.Len())

	got, ok := view.MatchAll(net.ParseIP("10.1.2.5"), func(dhcplb.SubnetOverride) bool { return true })
	require.True(t, ok)
	require.Equal(t, "10.0.0.9", got.Override.Host)

	// A republish with different content is visible through the same view.
	published.Store(buildSnapshot(t, Delta{
		Rules:   []Rule{{ID: 2, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.8"}},
		Version: 3,
	}))
	got, ok = view.MatchAll(net.ParseIP("10.1.2.5"), func(dhcplb.SubnetOverride) bool { return true })
	require.True(t, ok)
	require.Equal(t, "10.0.0.8", got.Override.Host)
}

// The view must forward exact lookups to the published trie, and report no
// match before any snapshot exists — the same contract MatchAll has.
func TestOverrideViewLookupForwards(t *testing.T) {
	var published atomic.Pointer[Snapshot]
	view := &overrideView{current: func() *Snapshot { return published.Load() }}

	_, ok := view.Lookup(cidr(t, "10.1.2.0/24"), func(dhcplb.SubnetOverride) bool { return true })
	require.False(t, ok, "Lookup reported a match before the first snapshot")

	published.Store(buildSnapshot(t, Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9"}},
		Version: 2,
	}))

	got, ok := view.Lookup(cidr(t, "10.1.2.0/24"), func(dhcplb.SubnetOverride) bool { return true })
	require.True(t, ok)
	require.Equal(t, "10.0.0.9", got.Override.Host)

	// Exactness is the point: neither a longer nor a shorter prefix is the rule.
	_, ok = view.Lookup(cidr(t, "10.1.2.0/25"), func(dhcplb.SubnetOverride) bool { return true })
	require.False(t, ok, "Lookup matched a /25 against a /24 rule")
	_, ok = view.Lookup(cidr(t, "10.1.0.0/16"), func(dhcplb.SubnetOverride) bool { return true })
	require.False(t, ok, "Lookup matched a /16 against a /24 rule")

	// Rejecting the sole candidate is a miss, not a fallthrough.
	_, ok = view.Lookup(cidr(t, "10.1.2.0/24"), func(dhcplb.SubnetOverride) bool { return false })
	require.False(t, ok, "rejected candidate still reported a match")
}

// The view satisfies the interface the request path reads through.
var _ dhcplb.SubnetOverrideSource = (*overrideView)(nil)

// The sourcer satisfies the interface the relay resolves tiers through.
var _ dhcplb.DHCPServerSourcer = (*sourcer)(nil)

// The applied-version gauge must only move on a successful apply. If it tracked
// fetches, the purge job would bin tombstones the relay had not taken on board.
func TestMetricsAppliedVersionOnlyMovesOnSuccess(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg, "relay-1", 4)

	const gauge = "dhcplb_overrides_applied_version"
	require.Equal(t, 0.0, testutil.ToFloat64(m.appliedVersion))

	m.observeApplied(buildSnapshot(t, Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9"}},
		Version: 12,
	}), false, false)
	require.Equal(t, 12.0, testutil.ToFloat64(m.appliedVersion), gauge+" should follow a successful apply")
	require.Equal(t, 1.0, testutil.ToFloat64(m.rules))
	require.Equal(t, 0.0, testutil.ToFloat64(m.lastSyncReset))
	require.Equal(t, 0.0, testutil.ToFloat64(m.consecutiveFail))

	// A failure must leave the applied version alone.
	m.observeFailure(1)
	require.Equal(t, 12.0, testutil.ToFloat64(m.appliedVersion),
		"a failed sync must not advance the applied version")
	require.Equal(t, 1.0, testutil.ToFloat64(m.consecutiveFail))
	require.Equal(t, 1.0, testutil.ToFloat64(m.syncFailures))

	// A success clears the consecutive failure count.
	m.observeApplied(buildSnapshot(t, Delta{Version: 13}), true, true)
	require.Equal(t, 13.0, testutil.ToFloat64(m.appliedVersion))
	require.Equal(t, 1.0, testutil.ToFloat64(m.lastSyncReset), "a reset must be reported as such")
	require.Equal(t, 1.0, testutil.ToFloat64(m.fromSnapshot))
	require.Equal(t, 0.0, testutil.ToFloat64(m.consecutiveFail))
}

func TestMetricsCountsDistinctServers(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg, "relay-1", 4)

	// The same server in both a pool and a tier counts once.
	m.observeApplied(buildSnapshot(t, Delta{
		Servers: []Server{
			{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable},
			{ID: 2, Host: "10.0.0.2", Family: 4},
		},
		Tiers:   []Tier{{ID: 10, Name: "edge", Family: 4}},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 1}, {ID: 101, TierID: 10, ServerID: 2}},
		Version: 1,
	}), false, false)

	require.Equal(t, 2.0, testutil.ToFloat64(m.servers))
	require.Equal(t, 1.0, testutil.ToFloat64(m.tiers))
}

func TestMetricsNilSafe(t *testing.T) {
	var m *Metrics
	// A store built without metrics must not have to nil-check at every call site.
	m.observeApplied(&Snapshot{}, false, false)
	m.observeFailure(3)
}

func TestMetricsRejectedCount(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg, "relay-1", 4)

	snap := buildSnapshot(t, Delta{
		Rules: []Rule{
			{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9"},
			{ID: 2, Prefix: cidr(t, "10.3.0.0/16"), TierID: 999},
		},
		Version: 4,
	})
	m.observeApplied(snap, false, false)
	require.Equal(t, 1.0, testutil.ToFloat64(m.rulesRejected))
}

func TestSourcerGetTier(t *testing.T) {
	snap := buildSnapshot(t, Delta{
		Servers: []Server{{ID: 1, Host: "10.0.0.1", Family: 4}, {ID: 2, Host: "10.0.0.2", Family: 4}},
		Tiers:   []Tier{{ID: 10, Name: "isc", Family: 4, Mode: TierModeFanOut}, {ID: 11, Name: "empty", Family: 4}},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 1}, {ID: 101, TierID: 10, ServerID: 2}},
		Version: 1,
	})
	src := newSourcer(func() *Snapshot { return snap })

	info, err := src.GetTier("isc")
	require.NoError(t, err)
	require.True(t, info.FanOut)
	require.Len(t, info.Servers, 2)

	_, err = src.GetTier("missing")
	require.ErrorContains(t, err, "not found")
	_, err = src.GetTier("empty")
	require.Error(t, err)

	var _ dhcplb.TierSourcer = src
}
