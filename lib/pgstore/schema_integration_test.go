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

// The schema must reject every rule shape that the JSON loader used to have to
// validate itself. Each of these is a write the API platform should fail on
// synchronously rather than the relay discovering it later.
func TestSchemaRejectsInvalidWrites(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	v4Tier := insertTier(t, pool, "edge", 4)
	v6Tier := insertTier(t, pool, "edge6", 6)
	v6Server := insertServer(t, pool, "2001:db8::1", 6, "stable")

	t.Run("cidr rejects host bits", func(t *testing.T) {
		_, err := pool.Exec(ctx,
			`INSERT INTO dhcplb_subnet_override (prefix, tier_id) VALUES ('10.1.2.99/24', $1)`,
			v4Tier)
		require.Error(t, err)
		// pgx surfaces the primary message; the "bits set to right of mask"
		// explanation is in the DETAIL field, which is not part of Error().
		require.Contains(t, err.Error(), "invalid cidr value")
	})

	t.Run("duplicate live prefix", func(t *testing.T) {
		insertRuleTier(t, pool, "10.9.0.0/16", v4Tier)
		_, err := pool.Exec(ctx,
			`INSERT INTO dhcplb_subnet_override (prefix, tier_id) VALUES ('10.9.0.0/16', $1)`,
			v4Tier)
		require.Error(t, err)
	})

	t.Run("v4 subnet cannot target a v6 tier", func(t *testing.T) {
		_, err := pool.Exec(ctx,
			`INSERT INTO dhcplb_subnet_override (prefix, tier_id) VALUES ('10.8.0.0/16', $1)`,
			v6Tier)
		require.Error(t, err)
		require.Contains(t, err.Error(), "foreign key")
	})

	t.Run("v4 tier cannot contain a v6 server", func(t *testing.T) {
		_, err := pool.Exec(ctx,
			`INSERT INTO dhcplb_tier_member (tier_id, server_id, family) VALUES ($1, $2, 4)`,
			v4Tier, v6Server)
		require.Error(t, err)
		require.Contains(t, err.Error(), "foreign key")
	})

	t.Run("tier member needs an existing server", func(t *testing.T) {
		_, err := pool.Exec(ctx,
			`INSERT INTO dhcplb_tier_member (tier_id, server_id, family) VALUES ($1, 999999, 4)`,
			v4Tier)
		require.Error(t, err)
	})

	t.Run("rule must route somewhere", func(t *testing.T) {
		_, err := pool.Exec(ctx,
			`INSERT INTO dhcplb_subnet_override (prefix) VALUES ('10.7.0.0/16')`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "dhcplb_subnet_routes_somewhere")
	})

	t.Run("host family must match prefix family", func(t *testing.T) {
		_, err := pool.Exec(ctx,
			`INSERT INTO dhcplb_subnet_override (prefix, host)
			 VALUES ('10.6.0.0/16', '2001:db8::5')`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "dhcplb_subnet_host_family")
	})

	t.Run("server family must be 4 or 6", func(t *testing.T) {
		_, err := pool.Exec(ctx,
			`INSERT INTO dhcplb_server (host, family) VALUES ('10.0.0.1', 5)`)
		require.Error(t, err)
	})

	t.Run("server pool must be stable or rc", func(t *testing.T) {
		_, err := pool.Exec(ctx,
			`INSERT INTO dhcplb_server (host, family, pool) VALUES ('10.0.0.77', 4, 'gold')`)
		require.Error(t, err)
	})
}

// A prefix must be reusable after removal. A plain unique constraint plus
// tombstones would block this, which is why the index is partial.
func TestSoftDeleteAllowsPrefixReuse(t *testing.T) {
	pool := testPool(t)

	tier := insertTier(t, pool, "edge", 4)
	id := insertRuleTier(t, pool, "10.5.0.0/16", tier)
	softDelete(t, pool, "dhcplb_subnet_override", id)

	// Same prefix again: allowed now the previous row is a tombstone.
	newID := insertRuleTier(t, pool, "10.5.0.0/16", tier)
	require.NotEqual(t, id, newID)
}

// Hard-deleting a live row would remove it with no tombstone, so a relay catching
// up would never learn it had gone. Purging an existing tombstone must still work,
// because that is how retention is enforced.
func TestHardDeleteBlockedForLiveRowsOnly(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	tier := insertTier(t, pool, "edge", 4)
	id := insertRuleTier(t, pool, "10.4.0.0/16", tier)

	_, err := pool.Exec(ctx, `DELETE FROM dhcplb_subnet_override WHERE id = $1`, id)
	require.Error(t, err)
	require.Contains(t, err.Error(), "hard delete of live row")

	softDelete(t, pool, "dhcplb_subnet_override", id)

	_, err = pool.Exec(ctx, `DELETE FROM dhcplb_subnet_override WHERE id = $1`, id)
	require.NoError(t, err, "purging a tombstone must be allowed")
}

// Every row written by one transaction must share a version. This is what makes
// the reader's cursor safe: versions are handed out under a row lock, so commit
// order matches version order.
func TestOneVersionPerTransaction(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	tier := insertTier(t, pool, "edge", 4)
	before := currentVersion(t, pool)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	for _, p := range []string{"10.20.0.0/16", "10.21.0.0/16", "10.22.0.0/16"} {
		_, err = tx.Exec(ctx,
			`INSERT INTO dhcplb_subnet_override (prefix, tier_id) VALUES ($1, $2)`, p, tier)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit(ctx))

	after := currentVersion(t, pool)
	require.Equal(t, before+1, after, "three inserts in one transaction is one version bump")

	rows, err := pool.Query(ctx,
		`SELECT DISTINCT version FROM dhcplb_subnet_override WHERE prefix << '10.16.0.0/12'`)
	require.NoError(t, err)
	defer rows.Close()

	var versions []int64
	for rows.Next() {
		var v int64
		require.NoError(t, rows.Scan(&v))
		versions = append(versions, v)
	}
	require.NoError(t, rows.Err())
	require.Len(t, versions, 1, "all rows in the transaction share one version")
	require.Equal(t, after, versions[0])
}

// A multi-row statement must produce a single notification, because every call to
// dhcplb_txn_version within the transaction returns the same payload and
// PostgreSQL folds identical payloads.
func TestMultiRowStatementNotifiesOnce(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	tier := insertTier(t, pool, "edge", 4)
	insertRuleTier(t, pool, "10.30.0.0/16", tier)
	insertRuleTier(t, pool, "10.31.0.0/16", tier)

	conn, err := pool.Acquire(ctx)
	require.NoError(t, err)
	defer conn.Release()

	_, err = conn.Exec(ctx, "LISTEN "+NotifyChannel)
	require.NoError(t, err)

	// One statement touching two rows.
	_, err = pool.Exec(ctx,
		`UPDATE dhcplb_subnet_override SET expires_at = now() + interval '1 day'
		  WHERE prefix << '10.30.0.0/15'`)
	require.NoError(t, err)

	n, err := conn.Conn().WaitForNotification(ctx)
	require.NoError(t, err)
	require.Equal(t, NotifyChannel, n.Channel)
	require.Equal(t, currentVersion(t, pool), mustParseInt(t, n.Payload))

	// No second notification should be queued for the same statement.
	shortCtx, cancel := contextWithShortDeadline()
	defer cancel()
	_, err = conn.Conn().WaitForNotification(shortCtx)
	require.Error(t, err, "the statement must fold into a single notification")
}

// The version counter is bumped by tier and server writes too, not just rules,
// so a membership change alone still wakes the relay.
func TestMembershipChangeBumpsVersion(t *testing.T) {
	pool := testPool(t)

	tier := insertTier(t, pool, "edge", 4)
	server := insertServer(t, pool, "10.0.0.1", 4, "stable")

	before := currentVersion(t, pool)
	insertMember(t, pool, tier, server, 4)
	require.Greater(t, currentVersion(t, pool), before)
}

// Applying the schema must record its version, and re-applying must never
// downgrade it — so running an older copy of the file against a newer database is
// harmless.
func TestSchemaVersionRecordedAndNeverDowngraded(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	var version int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT version FROM dhcplb_schema_version WHERE id = 1`).Scan(&version))
	require.Equal(t, SchemaVersion, version)

	// Pretend the database has been migrated ahead of this build.
	_, err := pool.Exec(ctx,
		`UPDATE dhcplb_schema_version SET version = $1 WHERE id = 1`, SchemaVersion+5)
	require.NoError(t, err)

	// Re-applying this (older) file must leave the higher version intact.
	_, err = pool.Exec(ctx, SchemaSQL)
	require.NoError(t, err)

	require.NoError(t, pool.QueryRow(ctx,
		`SELECT version FROM dhcplb_schema_version WHERE id = 1`).Scan(&version))
	require.Equal(t, SchemaVersion+5, version, "re-applying must not downgrade")

	// And the relay accepts a database that is ahead of it.
	require.NoError(t, checkSchemaVersion(ctx, newReader(pool, 4, 0)))
}

// The version check must read the real value through the reader, and refuse a
// database recorded as older than this build.
func TestSchemaVersionCheckAgainstRealDatabase(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	r := newReader(pool, 4, 0)

	got, err := r.ReadSchemaVersion(ctx)
	require.NoError(t, err)
	require.Equal(t, SchemaVersion, got)
	require.NoError(t, checkSchemaVersion(ctx, r))

	_, err = pool.Exec(ctx,
		`UPDATE dhcplb_schema_version SET version = 0 WHERE id = 1`)
	require.NoError(t, err)

	err = checkSchemaVersion(ctx, r)
	require.ErrorIs(t, err, errSchemaUnusable)
}

func TestSchemaTierMode(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	t.Run("default is balance", func(t *testing.T) {
		id := insertTier(t, pool, "plain", 4)
		var mode string
		require.NoError(t, pool.QueryRow(ctx, `SELECT mode FROM dhcplb_tier WHERE id = $1`, id).Scan(&mode))
		require.Equal(t, "balance", mode)
	})

	t.Run("fanout is v4 only", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO dhcplb_tier (name, family, mode) VALUES ('isc6', 6, 'fanout')`)
		require.Error(t, err)
		require.Contains(t, err.Error(), "dhcplb_tier_fanout_v4")
	})

	t.Run("unknown mode", func(t *testing.T) {
		_, err := pool.Exec(ctx, `INSERT INTO dhcplb_tier (name, family, mode) VALUES ('odd', 4, 'random')`)
		require.Error(t, err)
	})

	t.Run("a mode change bumps the version", func(t *testing.T) {
		id := insertTierMode(t, pool, "isc", 4, "balance")
		before := currentVersion(t, pool)
		_, err := pool.Exec(ctx, `UPDATE dhcplb_tier SET mode = 'fanout' WHERE id = $1`, id)
		require.NoError(t, err)
		var version int64
		require.NoError(t, pool.QueryRow(ctx, `SELECT version FROM dhcplb_tier WHERE id = $1`, id).Scan(&version))
		require.Greater(t, version, before)
	})
}

func TestSchemaTierAllDown(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)

	id := insertTier(t, pool, "plain2", 4)
	var policy string
	require.NoError(t, pool.QueryRow(ctx, `SELECT all_down FROM dhcplb_tier WHERE id = $1`, id).Scan(&policy))
	require.Equal(t, "open", policy)

	_, err := pool.Exec(ctx, `INSERT INTO dhcplb_tier (name, family, all_down) VALUES ('odd2', 4, 'sideways')`)
	require.Error(t, err)
}

// A database provisioned before the column existed gets it when the schema is
// re-applied, so "migrate the database, then roll the relays" works.
func TestSchemaAddsAllDownToExistingTable(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)
	_, err := pool.Exec(ctx, `ALTER TABLE dhcplb_tier DROP COLUMN all_down`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, SchemaSQL)
	require.NoError(t, err)
	id := insertTier(t, pool, "readded", 4)
	var policy string
	require.NoError(t, pool.QueryRow(ctx, `SELECT all_down FROM dhcplb_tier WHERE id = $1`, id).Scan(&policy))
	require.Equal(t, "open", policy)
}
