/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

// newWatermarkSyncer wires a syncer at a known cursor against a reader reporting
// a fixed version and watermark.
func newWatermarkSyncer(t *testing.T, cursor, version, watermark int64) (*syncer, *fakeReader) {
	t.Helper()
	o, err := Options{
		Family: 4, DSN: "unused", RelayID: "relay-test",
		SnapshotPath: filepath.Join(t.TempDir(), "snap.json"),
	}.withDefaults()
	require.NoError(t, err)

	r := &fakeReader{version: version, purgedBelow: watermark, all: Delta{Version: version}}
	sy := newSyncer(o, r, func(*Snapshot) {})
	sy.cursor = cursor
	return sy, r
}

// The retention job sets the watermark to the fleet-minimum applied version, so
// in the steady state every caught-up relay has cursor == watermark. That must
// not trigger a full read: an inclusive comparison here would make every relay
// re-read the entire table on every tick, silently reintroducing exactly the load
// the delta cursor exists to avoid.
func TestCaughtUpRelayDoesNotResetRepeatedly(t *testing.T) {
	sy, r := newWatermarkSyncer(t, 10, 10, 10)

	for range 5 {
		require.NoError(t, sy.syncOnce(context.Background()))
	}

	require.Equal(t, 0, r.allCalls,
		"a caught-up relay must not full-read when the watermark equals its cursor")
	require.Equal(t, 0, r.deltaCalls,
		"and with nothing changed it must not fetch rows either")
	require.Equal(t, int64(10), sy.cursor)
}

// One version below the watermark means a tombstone at the watermark itself may
// have been purged without this relay ever seeing it, so the cursor cannot be
// trusted.
func TestCursorOneBelowWatermarkResets(t *testing.T) {
	sy, r := newWatermarkSyncer(t, 9, 20, 10)

	require.NoError(t, sy.syncOnce(context.Background()))
	require.Equal(t, 1, r.allCalls, "a cursor below the watermark must escalate")
	require.Equal(t, 0, r.deltaCalls)
}

// The boundary in both directions, stated as one table so the discriminating case
// is impossible to lose in a refactor.
func TestWatermarkBoundary(t *testing.T) {
	for _, tc := range []struct {
		name              string
		cursor, watermark int64
		wantReset         bool
	}{
		{"far above", 100, 10, false},
		{"one above", 11, 10, false},
		{"equal", 10, 10, false},
		{"one below", 9, 10, true},
		{"far below", 1, 10, true},
		{"no watermark set", 5, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sy, r := newWatermarkSyncer(t, tc.cursor, 200, tc.watermark)
			require.NoError(t, sy.syncOnce(context.Background()))

			if tc.wantReset {
				require.Equal(t, 1, r.allCalls)
				require.Equal(t, 0, r.deltaCalls)
				return
			}
			require.Equal(t, 0, r.allCalls)
			require.Equal(t, 1, r.deltaCalls)
		})
	}
}

// The same boundary applies to the mid-sync re-check, which reads the watermark
// from the same snapshot as the rows.
func TestMidSyncWatermarkBoundary(t *testing.T) {
	t.Run("equal does not reset", func(t *testing.T) {
		r := &racingReader{fakeReader: fakeReader{version: 30, all: Delta{Version: 30}}}
		sy, _ := newWatermarkSyncer(t, 10, 30, 5)
		sy.reader = r
		r.version = 30
		r.purgedBelow = 5
		r.deltas = map[int64]Delta{10: {Version: 30, PurgedBelow: 10}}

		require.NoError(t, sy.syncOnce(context.Background()))
		require.Equal(t, 0, r.allCalls,
			"a watermark equal to the cursor mid-sync is still safe")
	})

	t.Run("above resets", func(t *testing.T) {
		r := &racingReader{fakeReader: fakeReader{version: 30, all: Delta{Version: 30}}}
		sy, _ := newWatermarkSyncer(t, 10, 30, 5)
		sy.reader = r
		r.version = 30
		r.purgedBelow = 5
		r.deltas = map[int64]Delta{10: {Version: 30, PurgedBelow: 11}}

		require.NoError(t, sy.syncOnce(context.Background()))
		require.Equal(t, 1, r.allCalls,
			"a watermark that rises above the cursor mid-sync must escalate")
	})
}

// A full read must be counted where the read happens, and a delta must not be
// counted as one.
func TestFullReadAndDeltaCountersDistinguish(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg, "relay-test", 4)

	o, err := Options{
		Family: 4, DSN: "unused", RelayID: "relay-test",
		SnapshotPath: filepath.Join(t.TempDir(), "snap.json"),
		Metrics:      m,
	}.withDefaults()
	require.NoError(t, err)

	r := &fakeReader{version: 5, all: Delta{Version: 5}}
	sy := newSyncer(o, r, func(*Snapshot) {})

	// Cold start: one full read, no delta.
	require.NoError(t, sy.syncOnce(context.Background()))
	require.Equal(t, 1.0, testutil.ToFloat64(m.fullReads))
	require.Equal(t, 0.0, testutil.ToFloat64(m.deltaSyncs))

	// A change: one delta, still one full read.
	r.version = 6
	r.deltas = map[int64]Delta{
		5: {Rules: []Rule{{ID: 1, Prefix: cidr(t, "10.1.0.0/16"), Host: "10.0.0.9"}}, Version: 6},
	}
	require.NoError(t, sy.syncOnce(context.Background()))
	require.Equal(t, 1.0, testutil.ToFloat64(m.fullReads))
	require.Equal(t, 1.0, testutil.ToFloat64(m.deltaSyncs))

	// An unchanged version does neither.
	require.NoError(t, sy.syncOnce(context.Background()))
	require.Equal(t, 1.0, testutil.ToFloat64(m.fullReads))
	require.Equal(t, 1.0, testutil.ToFloat64(m.deltaSyncs))
}

// Restoring from the on-disk snapshot reads no rows, so it must not be counted as
// a full read — otherwise every restart would look like a cursor invalidation.
func TestSnapshotRestoreIsNotCountedAsFullRead(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg, "relay-test", 4)

	path := filepath.Join(t.TempDir(), "snap.json")
	require.NoError(t, writeSnapshot(path, newSnapFile(4, 42, 7, Delta{
		Rules: []Rule{{ID: 1, Prefix: cidr(t, "10.1.0.0/16"), Host: "10.0.0.9"}},
	})))

	o, err := Options{
		Family: 4, DSN: "unused", RelayID: "relay-test",
		SnapshotPath: path, Metrics: m,
	}.withDefaults()
	require.NoError(t, err)

	sy := newSyncer(o, &fakeReader{}, func(*Snapshot) {})
	require.True(t, sy.restoreFromSnapshot())

	require.Equal(t, 0.0, testutil.ToFloat64(m.fullReads),
		"a snapshot restore reads no rows from the database")
}

// Each read kind must land in its own histogram series.
func TestQueryDurationHistogramByKind(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg, "relay-test", 4)

	o, err := Options{
		Family: 4, DSN: "unused", RelayID: "relay-test",
		SnapshotPath: filepath.Join(t.TempDir(), "snap.json"),
		Metrics:      m,
	}.withDefaults()
	require.NoError(t, err)

	r := &fakeReader{version: 5, all: Delta{Version: 5}}
	sy := newSyncer(o, r, func(*Snapshot) {})

	// A zero cursor escalates before the version is consulted, so a cold start
	// records only the full read.
	require.NoError(t, sy.syncOnce(context.Background()))
	require.Equal(t, 1, testutil.CollectAndCount(m.queryTime))

	// A subsequent sync records the version check and the delta too.
	r.version = 6
	r.deltas = map[int64]Delta{5: {Version: 6}}
	require.NoError(t, sy.syncOnce(context.Background()))

	require.Equal(t, 3, testutil.CollectAndCount(m.queryTime),
		"full, version and delta should each have their own series")
}
