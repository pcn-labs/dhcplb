/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadAllReturnsLiveStateOnly(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	server := insertServer(t, pool, "10.0.0.1", 4, PoolStable)
	tier := insertTier(t, pool, "edge", 4)
	insertMember(t, pool, tier, server, 4)
	keep := insertRuleTier(t, pool, "10.1.0.0/16", tier)
	gone := insertRuleTier(t, pool, "10.2.0.0/16", tier)
	softDelete(t, pool, "dhcplb_subnet_override", gone)

	d, err := newReader(pool, 4, 0).ReadAll(ctx)
	require.NoError(t, err)

	require.Len(t, d.Rules, 1, "a full read excludes tombstones")
	require.Equal(t, keep, d.Rules[0].ID)
	require.Equal(t, "10.1.0.0/16", d.Rules[0].Prefix.String())
	require.Len(t, d.Servers, 1)
	require.Len(t, d.Tiers, 1)
	require.Len(t, d.Members, 1)
	require.Equal(t, currentVersion(t, pool), d.Version)
}

func TestReadDeltaReturnsOnlyNewerRowsIncludingTombstones(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	server := insertServer(t, pool, "10.0.0.1", 4, PoolStable)
	tier := insertTier(t, pool, "edge", 4)
	insertMember(t, pool, tier, server, 4)
	old := insertRuleTier(t, pool, "10.1.0.0/16", tier)

	cursor := currentVersion(t, pool)

	// Changes after the cursor: one new rule and one deletion.
	fresh := insertRuleTier(t, pool, "10.2.0.0/16", tier)
	softDelete(t, pool, "dhcplb_subnet_override", old)

	d, err := newReader(pool, 4, 0).ReadDelta(ctx, cursor)
	require.NoError(t, err)

	require.Len(t, d.Rules, 2, "the new rule and the tombstone")
	byID := map[int64]Rule{}
	for _, r := range d.Rules {
		byID[r.ID] = r
	}
	require.False(t, byID[fresh].Deleted)
	require.True(t, byID[old].Deleted, "a deletion must reach the relay as a tombstone")

	require.Empty(t, d.Servers, "unchanged rows must not be re-sent")
	require.Empty(t, d.Tiers)
	require.Empty(t, d.Members)
}

func TestReadDeltaEmptyWhenNothingChanged(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	tier := insertTier(t, pool, "edge", 4)
	insertRuleTier(t, pool, "10.1.0.0/16", tier)
	cursor := currentVersion(t, pool)

	d, err := newReader(pool, 4, 0).ReadDelta(ctx, cursor)
	require.NoError(t, err)
	require.True(t, d.Empty(), "an idle relay must fetch no rows at all")
	require.Equal(t, cursor, d.Version)
}

// A burst larger than the page size must still arrive as one complete delta.
// This is the bulk case that would otherwise become an unbounded single query.
func TestReadDeltaPagesLargeBurst(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	tier := insertTier(t, pool, "edge", 4)
	cursor := currentVersion(t, pool)

	const total = 250
	batch := make([][]any, 0, total)
	for i := range total {
		batch = append(batch, []any{fmt.Sprintf("10.%d.%d.0/24", i/256, i%256), tier})
	}
	for _, args := range batch {
		_, err := pool.Exec(ctx,
			`INSERT INTO dhcplb_subnet_override (prefix, tier_id) VALUES ($1, $2)`,
			args...)
		require.NoError(t, err)
	}

	// A page size that forces several round trips, including an exact boundary.
	for _, pageSize := range []int{1, 7, 50, total, total + 1} {
		d, err := newReader(pool, 4, pageSize).ReadDelta(ctx, cursor)
		require.NoError(t, err)
		require.Len(t, d.Rules, total, "page size %d must not lose or duplicate rows", pageSize)

		seen := make(map[int64]struct{}, total)
		for _, r := range d.Rules {
			_, dup := seen[r.ID]
			require.False(t, dup, "row %d returned twice with page size %d", r.ID, pageSize)
			seen[r.ID] = struct{}{}
		}
	}
}

func TestReadDeltaFiltersByFamily(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	v4Tier := insertTier(t, pool, "edge", 4)
	v6Tier := insertTier(t, pool, "edge6", 6)
	insertRuleTier(t, pool, "10.1.0.0/16", v4Tier)
	insertRuleTier(t, pool, "2001:db8::/32", v6Tier)

	v4, err := newReader(pool, 4, 0).ReadAll(ctx)
	require.NoError(t, err)
	require.Len(t, v4.Rules, 1)
	require.Equal(t, "10.1.0.0/16", v4.Rules[0].Prefix.String())
	require.Len(t, v4.Tiers, 1)

	v6, err := newReader(pool, 6, 0).ReadAll(ctx)
	require.NoError(t, err)
	require.Len(t, v6.Rules, 1)
	require.Equal(t, "2001:db8::/32", v6.Rules[0].Prefix.String())
	require.Len(t, v6.Tiers, 1)
}

func TestReadVersionReflectsCounterAndWatermark(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	r := newReader(pool, 4, 0)

	version, purged, err := r.ReadVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), version)
	require.Equal(t, int64(0), purged)

	insertTier(t, pool, "edge", 4)
	_, err = pool.Exec(ctx,
		`UPDATE dhcplb_config_version SET purged_below_version = 5 WHERE id = 1`)
	require.NoError(t, err)

	version, purged, err = r.ReadVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, currentVersion(t, pool), version)
	require.Equal(t, int64(5), purged)
}

// Ports and pools are nullable; a NULL port means "use the family default" and a
// NULL pool means the server is reachable only through a tier.
func TestReadHandlesNullableServerColumns(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	var withPort int64
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO dhcplb_server (host, port, family, pool)
		 VALUES ('10.0.0.2', 6767, 4, 'rc') RETURNING id`).Scan(&withPort))
	tierOnly := insertServer(t, pool, "10.0.0.3", 4, "")

	d, err := newReader(pool, 4, 0).ReadAll(ctx)
	require.NoError(t, err)

	byID := map[int64]Server{}
	for _, s := range d.Servers {
		byID[s.ID] = s
	}
	require.Equal(t, 6767, byID[withPort].Port)
	require.Equal(t, PoolRC, byID[withPort].Pool)
	require.Equal(t, 0, byID[tierOnly].Port, "a NULL port reads as 0, meaning family default")
	require.Empty(t, byID[tierOnly].Pool)

	// And the model turns that into the right concrete port.
	srv, err := byID[tierOnly].DHCPServer()
	require.NoError(t, err)
	require.Equal(t, 67, srv.Port)
}

func TestReadHandlesHostAndExpiryColumns(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	_, err := pool.Exec(ctx,
		`INSERT INTO dhcplb_subnet_override (prefix, host, expires_at)
		 VALUES ('10.1.0.0/16', '10.0.0.9', '2027-05-06 14:00:00+00')`)
	require.NoError(t, err)
	tier := insertTier(t, pool, "edge", 4)
	insertRuleTier(t, pool, "10.2.0.0/16", tier)

	d, err := newReader(pool, 4, 0).ReadAll(ctx)
	require.NoError(t, err)

	byPrefix := map[string]Rule{}
	for _, r := range d.Rules {
		byPrefix[r.Prefix.String()] = r
	}

	host := byPrefix["10.1.0.0/16"]
	require.Equal(t, "10.0.0.9", host.Host)
	require.True(t, host.HasExpiry)
	require.Equal(t, 2027, host.ExpiresAt.UTC().Year())
	require.Zero(t, host.TierID)

	tiered := byPrefix["10.2.0.0/16"]
	require.Empty(t, tiered.Host)
	require.False(t, tiered.HasExpiry)
	require.Equal(t, tier, tiered.TierID)
}

// A read must round-trip into a serving index, which is the real contract between
// the reader and the rest of the package.
func TestReadFeedsIndexEndToEnd(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	server := insertServer(t, pool, "10.0.0.1", 4, PoolStable)
	tier := insertTier(t, pool, "edge", 4)
	insertMember(t, pool, tier, server, 4)
	insertRuleTier(t, pool, "10.1.2.0/25", tier)
	insertRuleHost(t, pool, "10.0.0.0/8", "10.0.0.9")

	d, err := newReader(pool, 4, 0).ReadAll(ctx)
	require.NoError(t, err)

	snap, err := newRebuildIndex(4).Reset(d)
	require.NoError(t, err)
	require.Equal(t, 2, snap.Rules.Len())
	require.Zero(t, snap.Rejected)

	got, ok := lookup(t, snap, "10.1.2.5")
	require.True(t, ok)
	require.Equal(t, "edge", got.Override.Tier, "the /25 wins and resolves to its tier")

	got, ok = lookup(t, snap, "10.9.9.9")
	require.True(t, ok)
	require.Equal(t, "10.0.0.9", got.Override.Host)
}

// A missing version row is a real misconfiguration — the schema seeds it — and
// must surface as an error rather than a silent zero cursor, which would look
// like "nothing has ever changed".
func TestReadVersionErrorsWhenRowMissing(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	_, err := pool.Exec(ctx, `DELETE FROM dhcplb_config_version WHERE id = 1`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(),
			`INSERT INTO dhcplb_config_version (id) VALUES (1) ON CONFLICT (id) DO NOTHING`)
		require.NoError(t, err)
	})

	r := newReader(pool, 4, 0)

	_, _, err = r.ReadVersion(ctx)
	require.Error(t, err)
	require.Contains(t, err.Error(), "reading change version")

	// And a full read fails for the same reason rather than returning empty state
	// that would wipe the relay's rules.
	_, err = r.ReadAll(ctx)
	require.Error(t, err)
}

func TestReadReturnsTierMode(t *testing.T) {
	pool := testPool(t)
	r := newReader(pool, 4, 0)
	insertTierMode(t, pool, "isc", 4, "fanout")
	_, err := pool.Exec(testCtx(t), `UPDATE dhcplb_tier SET all_down = 'fallthrough' WHERE name = 'isc'`)
	require.NoError(t, err)

	d, err := r.ReadAll(testCtx(t))
	require.NoError(t, err)
	require.Len(t, d.Tiers, 1)
	require.Equal(t, TierModeFanOut, d.Tiers[0].Mode)
	require.Equal(t, "fallthrough", d.Tiers[0].AllDown)
}
