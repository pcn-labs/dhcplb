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
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// These two need databases in specific states that the shared integration
// database cannot be put into without disrupting other tests, so they are opt-in:
//
//	DHCPLB_PROBE_NOSCHEMA_DSN  a reachable database with the schema NOT applied
//	DHCPLB_PROBE_READY_DSN     a reachable database with the schema applied
const (
	probeNoSchemaEnv = "DHCPLB_PROBE_NOSCHEMA_DSN"
	probeReadyEnv    = "DHCPLB_PROBE_READY_DSN"
)

// A reachable database with no schema must be refused with a message naming the
// remedy. Reporting it as unreachable would send an operator to check networking
// instead of provisioning the database.
func TestStartupRefusesUnprovisionedDatabase(t *testing.T) {
	dsn := os.Getenv(probeNoSchemaEnv)
	if dsn == "" {
		t.Skipf("%s not set; skipping unprovisioned-database probe", probeNoSchemaEnv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, err := New(ctx, Options{
		DSN:          dsn,
		SnapshotPath: filepath.Join(t.TempDir(), "snap.json"),
		Family:       4,
		MaxBackoff:   time.Second,
	})
	require.Error(t, err)
	require.ErrorIs(t, err, errSchemaUnusable)
	require.Contains(t, err.Error(), "-print-schema",
		"the error must tell the operator how to fix it")
	require.NotContains(t, err.Error(), "could not be read",
		"a reachable database must not be described as unreadable")
}

// And a database provisioned from the emitted schema must start cleanly, which is
// what proves the file is applicable externally with no help from the binary.
func TestStartupAcceptsExternallyProvisionedDatabase(t *testing.T) {
	dsn := os.Getenv(probeReadyEnv)
	if dsn == "" {
		t.Skipf("%s not set; skipping provisioned-database probe", probeReadyEnv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	store, err := New(ctx, Options{
		DSN:          dsn,
		SnapshotPath: filepath.Join(t.TempDir(), "snap.json"),
		Family:       4,
		MaxBackoff:   time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	require.NotNil(t, store.Current(), "a provisioned database should yield a snapshot")
}
