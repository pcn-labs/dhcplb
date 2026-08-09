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

func TestServerDHCPServer(t *testing.T) {
	t.Run("v4 literal takes the v4 default port", func(t *testing.T) {
		srv, err := Server{ID: 1, Host: "10.0.0.1", Family: 4}.DHCPServer()
		require.NoError(t, err)
		require.Equal(t, 67, srv.Port)
		require.Equal(t, "10.0.0.1", srv.Hostname)
	})

	t.Run("v6 literal takes the v6 default port", func(t *testing.T) {
		srv, err := Server{ID: 1, Host: "2001:db8::1", Family: 6}.DHCPServer()
		require.NoError(t, err)
		require.Equal(t, 547, srv.Port)
	})

	t.Run("explicit port is honoured", func(t *testing.T) {
		srv, err := Server{ID: 1, Host: "10.0.0.1", Port: 6767, Family: 4}.DHCPServer()
		require.NoError(t, err)
		require.Equal(t, 6767, srv.Port)
	})

	// A host of the wrong family would otherwise be sent traffic on the wrong
	// port, which is the failure load-time validation exists to prevent.
	t.Run("v6 literal rejected for a v4 server", func(t *testing.T) {
		_, err := Server{ID: 7, Host: "2001:db8::1", Family: 4}.DHCPServer()
		require.Error(t, err)
		require.Contains(t, err.Error(), "not an IPv4 address")
	})

	t.Run("v4 literal rejected for a v6 server", func(t *testing.T) {
		_, err := Server{ID: 8, Host: "10.0.0.1", Family: 6}.DHCPServer()
		require.Error(t, err)
		require.Contains(t, err.Error(), "not an IPv6 address")
	})

	t.Run("unsupported family", func(t *testing.T) {
		_, err := Server{ID: 9, Host: "10.0.0.1", Family: 5}.DHCPServer()
		require.Error(t, err)
		require.Contains(t, err.Error(), "unsupported family")
	})

	// Host lists may contain names, matching what the file sourcer accepts.
	t.Run("hostname is resolved", func(t *testing.T) {
		srv, err := Server{ID: 2, Host: "localhost", Family: 4}.DHCPServer()
		require.NoError(t, err)
		require.Equal(t, "localhost", srv.Hostname, "the configured name is preserved")
		require.True(t, srv.Address.To4() != nil, "and resolves to a v4 address")
	})

	t.Run("unresolvable hostname is an error", func(t *testing.T) {
		_, err := Server{ID: 3, Host: "no.such.host.invalid.", Family: 4}.DHCPServer()
		require.Error(t, err)
		require.Contains(t, err.Error(), "cannot resolve")
	})
}

func TestDefaultPort(t *testing.T) {
	require.Equal(t, 67, defaultPort(4))
	require.Equal(t, 547, defaultPort(6))
	require.Equal(t, 67, defaultPort(0), "an unknown family falls back to the v4 port")
}

func TestRuleOverride(t *testing.T) {
	t.Run("host rule carries no tier", func(t *testing.T) {
		o := Rule{Host: "10.0.0.9"}.override("")
		require.Equal(t, "10.0.0.9", o.Host)
		require.Empty(t, o.Tier)
		require.Empty(t, o.Expiration)
	})

	t.Run("tier rule carries the resolved name", func(t *testing.T) {
		o := Rule{TierID: 10}.override("edge")
		require.Equal(t, "edge", o.Tier)
		require.Empty(t, o.Host)
	})
}

// A tier of the wrong family must never be resolved by an index of another
// family, even though the database also prevents this pairing.
func TestIndexRejectsRuleTargetingOtherFamilyTier(t *testing.T) {
	ix := newRebuildIndex(4)

	snap, err := ix.Reset(Delta{
		Servers: []Server{{ID: 1, Host: "2001:db8::1", Family: 6, Pool: PoolStable}},
		Tiers:   []Tier{{ID: 10, Name: "edge6", Family: 6}},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 1}},
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.0.0/16"), TierID: 10}},
		Version: 1,
	})
	require.NoError(t, err)
	require.Equal(t, 0, snap.Rules.Len())
	require.Equal(t, 1, snap.Rejected)
}

// Two live rules cannot share a prefix in the database, but if one ever reached
// the index the duplicate must be rejected rather than corrupting the trie.
func TestIndexRejectsDuplicatePrefix(t *testing.T) {
	ix := newRebuildIndex(4)

	snap, err := ix.Reset(Delta{
		Rules: []Rule{
			{ID: 1, Prefix: cidr(t, "10.1.0.0/16"), Host: "10.0.0.1"},
			{ID: 2, Prefix: cidr(t, "10.1.0.0/16"), Host: "10.0.0.2"},
		},
		Version: 1,
	})
	require.NoError(t, err)
	require.Equal(t, 1, snap.Rules.Len())
	require.Equal(t, 1, snap.Rejected)

	// Sorted by id, so the lower id wins deterministically.
	got, ok := lookup(t, snap, "10.1.0.5")
	require.True(t, ok)
	require.Equal(t, "10.0.0.1", got.Override.Host)
}

// A server row that cannot be turned into a reachable server is dropped and
// counted, without failing the rest of the batch.
func TestIndexRejectsUnusableServer(t *testing.T) {
	ix := newRebuildIndex(4)

	snap, err := ix.Reset(Delta{
		Servers: []Server{
			{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable},
			{ID: 2, Host: "no.such.host.invalid.", Family: 4, Pool: PoolStable},
		},
		Version: 1,
	})
	require.NoError(t, err)
	require.Len(t, snap.Stable, 1, "the usable server still loads")
	require.Equal(t, 1, snap.Rejected)
}

// Tombstones for rows the index never knew about must be harmless.
func TestIndexIgnoresUnknownTombstones(t *testing.T) {
	ix := newRebuildIndex(4)

	snap, err := ix.Apply(Delta{
		Servers: []Server{{ID: 99, Deleted: true}},
		Tiers:   []Tier{{ID: 99, Deleted: true}},
		Members: []Member{{ID: 99, Deleted: true}},
		Rules:   []Rule{{ID: 99, Deleted: true}},
		Version: 3,
	})
	require.NoError(t, err)
	require.Equal(t, 0, snap.Rules.Len())
	require.Equal(t, 0, snap.Rejected)
}

// A membership row pointing at a tier or server the index does not hold must be
// skipped rather than producing a phantom tier.
func TestIndexSkipsDanglingMembership(t *testing.T) {
	ix := newRebuildIndex(4)

	snap, err := ix.Reset(Delta{
		Tiers:   []Tier{{ID: 10, Name: "edge", Family: 4}},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 404}},
		Version: 1,
	})
	require.NoError(t, err)
	require.NotContains(t, snap.Tiers, "edge",
		"a tier whose only member is missing has no live members")
}

func TestCountServersIncludesRCPool(t *testing.T) {
	snap := buildSnapshot(t, Delta{
		Servers: []Server{
			{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable},
			{ID: 2, Host: "10.0.0.2", Family: 4, Pool: PoolRC},
		},
		Version: 1,
	})
	require.Equal(t, 2, countServers(snap))
}

func TestBoolGauge(t *testing.T) {
	require.Equal(t, 1.0, boolGauge(true))
	require.Equal(t, 0.0, boolGauge(false))
}

func TestTrieWidth(t *testing.T) {
	require.Equal(t, uint8(32), trieWidth(4))
	require.Equal(t, uint8(128), trieWidth(6))
}
