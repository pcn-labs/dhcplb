/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// testDSNEnv names the environment variable holding a DSN for a throwaway
// PostgreSQL instance. Integration tests skip when it is unset so that
// `go test ./...` stays hermetic on a machine with no database.
const testDSNEnv = "DHCPLB_TEST_PG_DSN"

// testDSN returns the integration DSN, skipping the test when none is set.
func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv(testDSNEnv)
	if dsn == "" {
		t.Skipf("%s not set; skipping PostgreSQL integration test", testDSNEnv)
	}
	return dsn
}

// testCtx returns a context bounded so a hung database cannot wedge the suite.
func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// testPool connects to the integration database, applies the schema and empties
// every table, so each test starts from a known state.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := testCtx(t)

	pool, err := pgxpool.New(ctx, testDSN(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	require.NoError(t, pool.Ping(ctx))

	_, err = pool.Exec(ctx, SchemaSQL)
	require.NoError(t, err, "applying schema")

	truncateAll(t, pool)
	return pool
}

// truncateAll empties the override tables and resets the version counter.
// TRUNCATE does not fire the row and statement triggers used for versioning, so
// this leaves no spurious notifications behind.
func truncateAll(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := testCtx(t)

	_, err := pool.Exec(ctx, `
		TRUNCATE dhcplb_subnet_override, dhcplb_tier_member, dhcplb_tier, dhcplb_server
		RESTART IDENTITY CASCADE`)
	require.NoError(t, err)

	_, err = pool.Exec(ctx,
		`UPDATE dhcplb_config_version SET version = 0, purged_below_version = 0 WHERE id = 1`)
	require.NoError(t, err)

	// Reset explicitly: tests share one database, and the schema's upsert uses
	// GREATEST so re-applying it deliberately will not lower a version a previous
	// test raised.
	_, err = pool.Exec(ctx,
		`UPDATE dhcplb_schema_version SET version = $1 WHERE id = 1`, SchemaVersion)
	require.NoError(t, err)
}

// insertServer adds a backend server and returns its id. A pool of "" is stored
// as NULL, meaning the server is reachable only through a tier.
func insertServer(t *testing.T, pool *pgxpool.Pool, host string, family int, serverPool string) int64 {
	t.Helper()
	var poolArg any
	if serverPool != "" {
		poolArg = serverPool
	}
	var id int64
	err := pool.QueryRow(testCtx(t),
		`INSERT INTO dhcplb_server (host, family, pool) VALUES ($1, $2, $3) RETURNING id`,
		host, family, poolArg).Scan(&id)
	require.NoError(t, err)
	return id
}

// insertTier adds a tier and returns its id.
func insertTier(t *testing.T, pool *pgxpool.Pool, name string, family int) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(testCtx(t),
		`INSERT INTO dhcplb_tier (name, family) VALUES ($1, $2) RETURNING id`,
		name, family).Scan(&id)
	require.NoError(t, err)
	return id
}

// insertMember puts a server into a tier and returns the membership row id.
func insertMember(t *testing.T, pool *pgxpool.Pool, tierID, serverID int64, family int) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(testCtx(t),
		`INSERT INTO dhcplb_tier_member (tier_id, server_id, family)
		 VALUES ($1, $2, $3) RETURNING id`,
		tierID, serverID, family).Scan(&id)
	require.NoError(t, err)
	return id
}

// insertRuleTier adds a subnet override pointing at a tier and returns its id.
func insertRuleTier(t *testing.T, pool *pgxpool.Pool, prefix string, tierID int64) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(testCtx(t),
		`INSERT INTO dhcplb_subnet_override (prefix, tier_id) VALUES ($1, $2) RETURNING id`,
		prefix, tierID).Scan(&id)
	require.NoError(t, err)
	return id
}

// insertRuleHost adds a subnet override pointing at a fixed host.
func insertRuleHost(t *testing.T, pool *pgxpool.Pool, prefix, host string) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(testCtx(t),
		`INSERT INTO dhcplb_subnet_override (prefix, host) VALUES ($1, $2) RETURNING id`,
		prefix, host).Scan(&id)
	require.NoError(t, err)
	return id
}

// softDelete tombstones a row in the named table.
func softDelete(t *testing.T, pool *pgxpool.Pool, table string, id int64) {
	t.Helper()
	// #nosec: table is a test-supplied literal, never user input.
	_, err := pool.Exec(testCtx(t),
		`UPDATE `+table+` SET deleted_at = now() WHERE id = $1`, id)
	require.NoError(t, err)
}

// mustParseInt parses a NOTIFY payload as a version number.
func mustParseInt(t *testing.T, s string) int64 {
	t.Helper()
	v, err := strconv.ParseInt(s, 10, 64)
	require.NoError(t, err)
	return v
}

// contextWithShortDeadline returns a context that expires quickly, for asserting
// that nothing further arrives on a channel.
func contextWithShortDeadline() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 300*time.Millisecond)
}

// currentVersion reads the global change counter.
func currentVersion(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var v int64
	require.NoError(t, pool.QueryRow(testCtx(t),
		`SELECT version FROM dhcplb_config_version WHERE id = 1`).Scan(&v))
	return v
}

// insertTierMode adds a tier with an explicit mode and returns its id.
func insertTierMode(t *testing.T, pool *pgxpool.Pool, name string, family int, mode string) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(testCtx(t),
		`INSERT INTO dhcplb_tier (name, family, mode) VALUES ($1, $2, $3) RETURNING id`,
		name, family, mode).Scan(&id)
	require.NoError(t, err)
	return id
}
