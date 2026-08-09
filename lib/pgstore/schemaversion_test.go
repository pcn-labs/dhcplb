/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// The version declared in schema.sql and the Go constant must agree. If they
// drift, a relay would accept a database that does not have the columns it
// queries, and the failure would surface as a query error at sync time instead of
// a clear message at startup.
func TestSchemaFileVersionMatchesConstant(t *testing.T) {
	m := regexp.MustCompile(`(?m)^--\s*SCHEMA VERSION:\s*(\d+)\s*$`).
		FindStringSubmatch(SchemaSQL)
	require.Len(t, m, 2, "schema.sql must carry a 'SCHEMA VERSION: N' marker")

	declared, err := strconv.Atoi(m[1])
	require.NoError(t, err)
	require.Equal(t, SchemaVersion, declared,
		"schema.sql declares version %d but pgstore.SchemaVersion is %d",
		declared, SchemaVersion)
}

// The embedded copy must be the real file, not an empty string from a broken
// embed directive.
func TestEmbeddedSchemaLooksComplete(t *testing.T) {
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS dhcplb_schema_version",
		"CREATE TABLE IF NOT EXISTS dhcplb_server",
		"CREATE TABLE IF NOT EXISTS dhcplb_tier",
		"CREATE TABLE IF NOT EXISTS dhcplb_tier_member",
		"CREATE TABLE IF NOT EXISTS dhcplb_subnet_override",
		"dhcplb_txn_version",
		"dhcplb_block_live_delete",
	} {
		require.Contains(t, SchemaSQL, want)
	}
}

// fakeSchemaReader reports a fixed schema version or error.
type fakeSchemaReader struct {
	version int
	err     error
}

func (f fakeSchemaReader) ReadSchemaVersion(context.Context) (int, error) {
	return f.version, f.err
}

func TestCheckSchemaVersion(t *testing.T) {
	ctx := context.Background()

	t.Run("matching version is accepted", func(t *testing.T) {
		require.NoError(t, checkSchemaVersion(ctx,
			fakeSchemaReader{version: SchemaVersion}))
	})

	// A newer database must be accepted, so the database can be migrated before
	// the relays are rolled.
	t.Run("newer database is accepted", func(t *testing.T) {
		require.NoError(t, checkSchemaVersion(ctx,
			fakeSchemaReader{version: SchemaVersion + 5}))
	})

	t.Run("older database is refused", func(t *testing.T) {
		err := checkSchemaVersion(ctx, fakeSchemaReader{version: SchemaVersion - 1})
		require.Error(t, err)
		require.ErrorIs(t, err, errSchemaUnusable)
		require.Contains(t, err.Error(), "-print-schema",
			"the error should say how to fix it")
	})

	// No schema at all is the same class of problem as one that is too old, and
	// must name the remedy rather than looking like a connection fault.
	t.Run("missing schema is refused with guidance", func(t *testing.T) {
		err := checkSchemaVersion(ctx, fakeSchemaReader{
			err: fmt.Errorf("reading schema version: %w",
				&pgconn.PgError{Code: "42P01", Message: `relation "x" does not exist`}),
		})
		require.ErrorIs(t, err, errSchemaUnusable)
		require.Contains(t, err.Error(), "never been applied")
		require.Contains(t, err.Error(), "-print-schema",
			"the error should say how to fix it")
	})

	// A connection problem must not be reported as a schema problem.
	t.Run("read failure is passed through", func(t *testing.T) {
		err := checkSchemaVersion(ctx,
			fakeSchemaReader{err: errors.New("connection refused")})
		require.Error(t, err)
		require.NotErrorIs(t, err, errSchemaUnusable,
			"a dead connection is not an out-of-date schema")
	})
}

func TestSchemaMissingClassification(t *testing.T) {
	require.True(t, SchemaMissing(fmt.Errorf("wrapped: %w",
		&pgconn.PgError{Code: "42P01"})))
	require.False(t, SchemaMissing(&pgconn.PgError{Code: "42703"}),
		"undefined_column is a different problem")
	require.False(t, SchemaMissing(errors.New("connection refused")))
	require.False(t, SchemaMissing(nil))
}

// A reachable but unprovisioned database must not be reported as unreachable —
// that sends an operator to check networking instead of applying the DDL.
func TestStartupErrorDistinguishesMissingSchema(t *testing.T) {
	missing := startupError("/var/lib/dhcplb/snap.json",
		fmt.Errorf("full read: %w", &pgconn.PgError{
			Code: "42P01", Message: `relation "dhcplb_config_version" does not exist`,
		}))
	require.Contains(t, missing.Error(), "reachable but the dhcplb override schema is not present")
	require.NotContains(t, missing.Error(), "could not be read")

	unreachable := startupError("/var/lib/dhcplb/snap.json",
		errors.New("dial tcp: connection refused"))
	require.Contains(t, unreachable.Error(), "could not be read")
	require.NotContains(t, unreachable.Error(), "schema is not present")
}
