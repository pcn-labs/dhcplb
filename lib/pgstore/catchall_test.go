/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A /0 rule is a usable catch-all for relayed traffic: it loads, it matches an
// arbitrary address, and a more specific rule still beats it.
//
// It is NOT a catch-all for everything, because subnet overrides match on the
// relay agent IP and a packet with no relay information never matches any subnet
// rule — see handleSubnetOverride. Non-relayed clients therefore still fall
// through to the stable pool.
func TestCatchAllPrefixMatchesRelayedTraffic(t *testing.T) {
	ix := newRebuildIndex(4)
	snap, err := ix.Reset(Delta{
		Servers: []Server{{ID: 1, Host: "10.0.0.1", Family: 4}},
		Tiers:   []Tier{{ID: 10, Name: "catchall", Family: 4}},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 1}},
		Rules: []Rule{
			{ID: 1, Prefix: cidr(t, "0.0.0.0/0"), TierID: 10},
			{ID: 2, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9"},
		},
		Version: 1,
	})
	require.NoError(t, err)
	require.Equal(t, 2, snap.Rules.Len(), "a /0 rule must load")
	require.Zero(t, snap.Rejected)

	// Anything unmatched by a more specific rule hits the catch-all.
	got, ok := lookup(t, snap, "203.0.113.7")
	require.True(t, ok, "/0 should match an arbitrary address")
	require.Equal(t, "catchall", got.Override.Tier)

	// A more specific rule still wins over it.
	got, ok = lookup(t, snap, "10.1.2.5")
	require.True(t, ok)
	require.Equal(t, "10.0.0.9", got.Override.Host)
}
