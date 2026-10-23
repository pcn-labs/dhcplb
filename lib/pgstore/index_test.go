/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"net"
	"testing"
	"time"

	dhcplb "github.com/meta/dhcplb/lib"
	"github.com/stretchr/testify/require"
)

// cidr parses a prefix or fails the test.
func cidr(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	require.NoError(t, err)
	return n
}

// lookup resolves an address against a snapshot the way the request path does,
// accepting the first match unconditionally.
func lookup(t *testing.T, snap *Snapshot, addr string) (dhcplb.SubnetOverride, bool) {
	t.Helper()
	return snap.Rules.MatchAll(net.ParseIP(addr), func(dhcplb.SubnetOverride) bool {
		return true
	})
}

// seed returns a delta describing one tier with one member, so rules pointing at
// the tier are loadable.
func seed(t *testing.T) Delta {
	t.Helper()
	return Delta{
		Servers: []Server{{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable}},
		Tiers:   []Tier{{ID: 10, Name: "edge", Family: 4}},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 1}},
		Version: 1,
	}
}

func TestApplyAddsAndRemovesRule(t *testing.T) {
	ix := newRebuildIndex(4)

	snap, err := ix.Reset(seed(t))
	require.NoError(t, err)
	require.Equal(t, 0, snap.Rules.Len())

	snap, err = ix.Apply(Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), TierID: 10}},
		Version: 2,
	})
	require.NoError(t, err)
	require.Equal(t, 1, snap.Rules.Len())

	got, ok := lookup(t, snap, "10.1.2.5")
	require.True(t, ok)
	require.Equal(t, "edge", got.Override.Tier)

	// Tombstone the rule.
	snap, err = ix.Apply(Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), TierID: 10, Deleted: true}},
		Version: 3,
	})
	require.NoError(t, err)
	require.Equal(t, 0, snap.Rules.Len())

	_, ok = lookup(t, snap, "10.1.2.5")
	require.False(t, ok)
}

func TestApplyAllowsPrefixReuseUnderNewID(t *testing.T) {
	ix := newRebuildIndex(4)
	_, err := ix.Reset(seed(t))
	require.NoError(t, err)

	_, err = ix.Apply(Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9"}},
		Version: 2,
	})
	require.NoError(t, err)

	// A delete of the old row and an insert of a new row with the same prefix,
	// which is what a remove-then-re-add produces in one batch.
	snap, err := ix.Apply(Delta{
		Rules: []Rule{
			{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9", Deleted: true},
			{ID: 2, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.8"},
		},
		Version: 3,
	})
	require.NoError(t, err)
	require.Equal(t, 1, snap.Rules.Len())
	require.Equal(t, 0, snap.Rejected, "the re-added prefix must not collide")

	got, ok := lookup(t, snap, "10.1.2.5")
	require.True(t, ok)
	require.Equal(t, "10.0.0.8", got.Override.Host)
}

func TestLongestPrefixWinsAfterIncrementalApply(t *testing.T) {
	ix := newRebuildIndex(4)
	_, err := ix.Reset(seed(t))
	require.NoError(t, err)

	_, err = ix.Apply(Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.0.0.0/8"), Host: "10.0.0.100"}},
		Version: 2,
	})
	require.NoError(t, err)

	snap, err := ix.Apply(Delta{
		Rules:   []Rule{{ID: 2, Prefix: cidr(t, "10.1.2.0/25"), Host: "10.0.0.200"}},
		Version: 3,
	})
	require.NoError(t, err)

	got, ok := lookup(t, snap, "10.1.2.5")
	require.True(t, ok)
	require.Equal(t, "10.0.0.200", got.Override.Host, "the /25 must beat the /8")

	got, ok = lookup(t, snap, "10.9.9.9")
	require.True(t, ok)
	require.Equal(t, "10.0.0.100", got.Override.Host, "outside the /25 the /8 applies")
}

// The cross-table obligation: emptying a tier's membership must stop serving the
// rules that point at it, even though no rule row changed in that delta.
func TestEmptyingTierMembershipDisablesItsRules(t *testing.T) {
	ix := newRebuildIndex(4)
	_, err := ix.Reset(seed(t))
	require.NoError(t, err)

	snap, err := ix.Apply(Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), TierID: 10}},
		Version: 2,
	})
	require.NoError(t, err)
	require.Equal(t, 1, snap.Rules.Len())

	// Remove the tier's only member. No rule row is touched.
	snap, err = ix.Apply(Delta{
		Members: []Member{{ID: 100, TierID: 10, ServerID: 1, Deleted: true}},
		Version: 3,
	})
	require.NoError(t, err)
	require.Equal(t, 0, snap.Rules.Len(),
		"a rule whose tier lost its last member must not be served")
	require.NotContains(t, snap.Tiers, "edge")

	// Adding a member back re-enables it.
	snap, err = ix.Apply(Delta{
		Members: []Member{{ID: 101, TierID: 10, ServerID: 1}},
		Version: 4,
	})
	require.NoError(t, err)
	require.Equal(t, 1, snap.Rules.Len())
	require.Contains(t, snap.Tiers, "edge")
}

// Deleting the server itself, rather than the membership row, must have the same
// effect — the tier is left with no reachable members.
func TestDeletingLastServerDisablesTierRules(t *testing.T) {
	ix := newRebuildIndex(4)
	_, err := ix.Reset(seed(t))
	require.NoError(t, err)

	_, err = ix.Apply(Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), TierID: 10}},
		Version: 2,
	})
	require.NoError(t, err)

	snap, err := ix.Apply(Delta{
		Servers: []Server{{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable, Deleted: true}},
		Version: 3,
	})
	require.NoError(t, err)
	require.Equal(t, 0, snap.Rules.Len())
	require.Empty(t, snap.Stable, "a deleted server leaves the stable pool")
}

func TestUnusableRuleIsRejectedButBatchApplies(t *testing.T) {
	ix := newRebuildIndex(4)
	_, err := ix.Reset(seed(t))
	require.NoError(t, err)

	snap, err := ix.Apply(Delta{
		Rules: []Rule{
			{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9"},
			{ID: 2, Prefix: nil, Host: "10.0.0.9"},               // no prefix
			{ID: 3, Prefix: cidr(t, "10.3.0.0/16"), TierID: 999}, // unknown tier
			{ID: 4, Prefix: cidr(t, "10.4.0.0/16"), Host: "10.0.0.7"},
		},
		Version: 2,
	})
	require.NoError(t, err)
	require.Equal(t, 2, snap.Rules.Len(), "the good rules still load")
	require.Equal(t, 2, snap.Rejected)

	_, ok := lookup(t, snap, "10.1.2.5")
	require.True(t, ok)
	_, ok = lookup(t, snap, "10.4.0.5")
	require.True(t, ok)
	_, ok = lookup(t, snap, "10.3.0.5")
	require.False(t, ok)
}

// Reset must replace rather than merge. A rule that existed before and is absent
// from the reset delta has to disappear — that is the whole point of escalating to
// a reset when tombstones may have been purged.
func TestResetReplacesRatherThanMerges(t *testing.T) {
	ix := newRebuildIndex(4)
	_, err := ix.Reset(seed(t))
	require.NoError(t, err)

	_, err = ix.Apply(Delta{
		Rules: []Rule{
			{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9"},
			{ID: 2, Prefix: cidr(t, "10.2.0.0/16"), Host: "10.0.0.8"},
		},
		Version: 2,
	})
	require.NoError(t, err)

	// A full read that no longer contains rule 1.
	snap, err := ix.Reset(Delta{
		Servers: []Server{{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable}},
		Tiers:   []Tier{{ID: 10, Name: "edge", Family: 4}},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 1}},
		Rules:   []Rule{{ID: 2, Prefix: cidr(t, "10.2.0.0/16"), Host: "10.0.0.8"}},
		Version: 9,
	})
	require.NoError(t, err)
	require.Equal(t, 1, snap.Rules.Len())

	_, ok := lookup(t, snap, "10.1.2.5")
	require.False(t, ok, "a rule absent from the reset delta must be gone")
	_, ok = lookup(t, snap, "10.2.0.5")
	require.True(t, ok)
}

func TestApplyMergesRatherThanReplaces(t *testing.T) {
	ix := newRebuildIndex(4)
	_, err := ix.Reset(seed(t))
	require.NoError(t, err)

	_, err = ix.Apply(Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9"}},
		Version: 2,
	})
	require.NoError(t, err)

	// A later delta that mentions a different rule must not drop the first.
	snap, err := ix.Apply(Delta{
		Rules:   []Rule{{ID: 2, Prefix: cidr(t, "10.2.0.0/16"), Host: "10.0.0.8"}},
		Version: 3,
	})
	require.NoError(t, err)
	require.Equal(t, 2, snap.Rules.Len())
}

func TestHostBeatsTier(t *testing.T) {
	ix := newRebuildIndex(4)
	_, err := ix.Reset(seed(t))
	require.NoError(t, err)

	snap, err := ix.Apply(Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9", TierID: 10}},
		Version: 2,
	})
	require.NoError(t, err)

	got, ok := lookup(t, snap, "10.1.2.5")
	require.True(t, ok)
	require.Equal(t, "10.0.0.9", got.Override.Host)
	require.Empty(t, got.Override.Tier, "a host rule needs no tier resolution")
}

// A rule with a host must load even when its tier is empty, because the host is
// what routing will use.
func TestHostRuleLoadsDespiteEmptyTier(t *testing.T) {
	ix := newRebuildIndex(4)
	_, err := ix.Reset(Delta{
		Tiers:   []Tier{{ID: 10, Name: "edge", Family: 4}},
		Version: 1,
	})
	require.NoError(t, err)

	snap, err := ix.Apply(Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9", TierID: 10}},
		Version: 2,
	})
	require.NoError(t, err)
	require.Equal(t, 1, snap.Rules.Len())
	require.Equal(t, 0, snap.Rejected)
}

func TestPoolAssignment(t *testing.T) {
	ix := newRebuildIndex(4)

	snap, err := ix.Reset(Delta{
		Servers: []Server{
			{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable},
			{ID: 2, Host: "10.0.0.2", Family: 4, Pool: PoolRC},
			{ID: 3, Host: "10.0.0.3", Family: 4}, // tier-only
		},
		Tiers:   []Tier{{ID: 10, Name: "special", Family: 4}},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 3}},
		Version: 1,
	})
	require.NoError(t, err)

	require.Len(t, snap.Stable, 1)
	require.Len(t, snap.RC, 1)
	require.Len(t, snap.Tiers["special"].Servers, 1,
		"a tier-only server is reachable through its tier")
	require.Equal(t, "10.0.0.3", snap.Tiers["special"].Servers[0].Hostname)
}

func TestOtherFamilyRowsIgnored(t *testing.T) {
	ix := newRebuildIndex(4)

	snap, err := ix.Reset(Delta{
		Servers: []Server{
			{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable},
			{ID: 2, Host: "2001:db8::1", Family: 6, Pool: PoolStable},
		},
		Tiers: []Tier{
			{ID: 10, Name: "edge", Family: 4},
			{ID: 11, Name: "edge6", Family: 6},
		},
		Members: []Member{
			{ID: 100, TierID: 10, ServerID: 1},
			{ID: 101, TierID: 11, ServerID: 2},
		},
		Version: 1,
	})
	require.NoError(t, err)

	require.Len(t, snap.Stable, 1, "only the v4 server belongs to a v4 index")
	require.Contains(t, snap.Tiers, "edge")
	require.NotContains(t, snap.Tiers, "edge6")
}

// Expiry is formatted for the request path but never evaluated here: dropping
// expired rules at sync time would leave one live until the next sync.
func TestExpiryIsPassedThroughNotEvaluated(t *testing.T) {
	ix := newRebuildIndex(4)
	_, err := ix.Reset(seed(t))
	require.NoError(t, err)

	past := time.Date(2020, 1, 2, 3, 4, 0, 0, time.UTC)
	snap, err := ix.Apply(Delta{
		Rules: []Rule{{
			ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9",
			ExpiresAt: past, HasExpiry: true,
		}},
		Version: 2,
	})
	require.NoError(t, err)
	require.Equal(t, 1, snap.Rules.Len(), "an expired rule still loads")

	got, ok := lookup(t, snap, "10.1.2.5")
	require.True(t, ok)
	require.Equal(t, "2020/01/02 03:04 +0000", got.Override.Expiration)

	// And the string must be parseable by the layout the request path uses.
	parsed, err := time.Parse(expirationLayout, got.Override.Expiration)
	require.NoError(t, err)
	require.True(t, parsed.Equal(past))
}

func TestRuleWithoutExpiryHasEmptyExpiration(t *testing.T) {
	ix := newRebuildIndex(4)
	_, err := ix.Reset(seed(t))
	require.NoError(t, err)

	snap, err := ix.Apply(Delta{
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9"}},
		Version: 2,
	})
	require.NoError(t, err)

	got, ok := lookup(t, snap, "10.1.2.5")
	require.True(t, ok)
	require.Empty(t, got.Override.Expiration)
}

func TestIPv6Index(t *testing.T) {
	ix := newRebuildIndex(6)

	snap, err := ix.Reset(Delta{
		Servers: []Server{{ID: 1, Host: "2001:db8::1", Family: 6, Pool: PoolStable}},
		Tiers:   []Tier{{ID: 10, Name: "edge6", Family: 6}},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 1}},
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "2001:db8:1::/48"), TierID: 10}},
		Version: 1,
	})
	require.NoError(t, err)
	require.Equal(t, 1, snap.Rules.Len())

	got, ok := lookup(t, snap, "2001:db8:1::5")
	require.True(t, ok)
	require.Equal(t, "edge6", got.Override.Tier)
	require.Equal(t, 547, snap.Stable[0].Port, "v6 servers take the v6 default port")
}

func TestSnapshotVersionTracksDelta(t *testing.T) {
	ix := newRebuildIndex(4)
	snap, err := ix.Reset(Delta{Version: 7})
	require.NoError(t, err)
	require.Equal(t, int64(7), snap.Version)

	snap, err = ix.Apply(Delta{Version: 11})
	require.NoError(t, err)
	require.Equal(t, int64(11), snap.Version)
}

func TestDeltaEmpty(t *testing.T) {
	require.True(t, Delta{Version: 3}.Empty())
	require.False(t, Delta{Rules: []Rule{{ID: 1}}}.Empty())
	require.False(t, Delta{Servers: []Server{{ID: 1}}}.Empty())
	require.False(t, Delta{Tiers: []Tier{{ID: 1}}}.Empty())
	require.False(t, Delta{Members: []Member{{ID: 1}}}.Empty())
}

func TestIndexCarriesTierMode(t *testing.T) {
	d := seed(t)
	d.Tiers = append(d.Tiers, Tier{ID: 11, Name: "isc", Family: 4, Mode: TierModeFanOut})
	d.Members = append(d.Members, Member{ID: 101, TierID: 11, ServerID: 1})
	snap, err := newRebuildIndex(4).Reset(d)
	require.NoError(t, err)
	require.True(t, snap.Tiers["isc"].FanOut)
	require.False(t, snap.Tiers["edge"].FanOut)
	require.Len(t, snap.Tiers["isc"].Servers, 1)
}

func TestIndexCarriesAllDown(t *testing.T) {
	d := seed(t)
	d.Tiers[0].AllDown = "closed"
	snap, err := newRebuildIndex(4).Reset(d)
	require.NoError(t, err)
	require.Equal(t, dhcplb.AllDownClosed, snap.Tiers["edge"].AllDown)
}
