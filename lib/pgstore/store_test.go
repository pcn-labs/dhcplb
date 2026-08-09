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
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

// fakeReader stands in for the database so the sync decision logic can be driven
// exactly, including failure modes a live database will not produce on demand.
type fakeReader struct {
	version     int64
	purgedBelow int64

	deltas map[int64]Delta // keyed by the cursor asked for
	all    Delta

	deltaCalls   int
	allCalls     int
	versionCalls int

	versionErr error
	deltaErr   error
	allErr     error
}

func (f *fakeReader) ReadVersion(context.Context) (int64, int64, error) {
	f.versionCalls++
	if f.versionErr != nil {
		return 0, 0, f.versionErr
	}
	return f.version, f.purgedBelow, nil
}

func (f *fakeReader) ReadDelta(_ context.Context, cursor int64) (Delta, error) {
	f.deltaCalls++
	if f.deltaErr != nil {
		return Delta{}, f.deltaErr
	}
	d, ok := f.deltas[cursor]
	if !ok {
		d = Delta{Version: f.version, PurgedBelow: f.purgedBelow}
	}
	if d.Version == 0 {
		d.Version = f.version
	}
	d.PurgedBelow = f.purgedBelow
	return d, nil
}

func (f *fakeReader) ReadAll(context.Context) (Delta, error) {
	f.allCalls++
	if f.allErr != nil {
		return Delta{}, f.allErr
	}
	d := f.all
	if d.Version == 0 {
		d.Version = f.version
	}
	d.PurgedBelow = f.purgedBelow
	return d, nil
}

// newTestSyncer wires a syncer over a fake reader, capturing what it publishes.
func newTestSyncer(t *testing.T, r deltaReader) (*syncer, func() *Snapshot) {
	t.Helper()
	var published *Snapshot
	o := Options{
		Family:       4,
		DSN:          "unused",
		SnapshotPath: filepath.Join(t.TempDir(), "snap.json"),
		RelayID:      "relay-test",
	}
	o, err := o.withDefaults()
	require.NoError(t, err)

	sy := newSyncer(o, r, func(s *Snapshot) { published = s })
	return sy, func() *Snapshot { return published }
}

func TestSyncerColdStartReadsEverything(t *testing.T) {
	r := &fakeReader{
		version: 5,
		all: Delta{
			Servers: []Server{{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable}},
			Tiers:   []Tier{{ID: 10, Name: "edge", Family: 4}},
			Members: []Member{{ID: 100, TierID: 10, ServerID: 1}},
			Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), TierID: 10}},
			Version: 5,
		},
	}
	sy, published := newTestSyncer(t, r)

	require.NoError(t, sy.syncOnce(context.Background()))
	require.Equal(t, 1, r.allCalls, "a zero cursor must read everything")
	require.Equal(t, 0, r.deltaCalls)
	require.Equal(t, int64(5), sy.cursor)
	require.Equal(t, 1, published().Rules.Len())
}

func TestSyncerSteadyStateUsesDelta(t *testing.T) {
	r := &fakeReader{
		version: 5,
		all: Delta{
			Tiers:   []Tier{{ID: 10, Name: "edge", Family: 4}},
			Version: 5,
		},
	}
	sy, published := newTestSyncer(t, r)
	require.NoError(t, sy.syncOnce(context.Background()))

	// A change arrives.
	r.version = 6
	r.deltas = map[int64]Delta{
		5: {Rules: []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9"}}, Version: 6},
	}

	require.NoError(t, sy.syncOnce(context.Background()))
	require.Equal(t, 1, r.allCalls, "no second full read")
	require.Equal(t, 1, r.deltaCalls)
	require.Equal(t, int64(6), sy.cursor)
	require.Equal(t, 1, published().Rules.Len())
}

// Nothing changed means no delta query at all: the cheap version check is what
// makes the periodic backstop nearly free.
func TestSyncerSkipsWorkWhenVersionUnchanged(t *testing.T) {
	r := &fakeReader{version: 5, all: Delta{Version: 5}}
	sy, _ := newTestSyncer(t, r)
	require.NoError(t, sy.syncOnce(context.Background()))

	require.NoError(t, sy.syncOnce(context.Background()))
	require.Equal(t, 0, r.deltaCalls, "an unchanged version must not fetch rows")
	require.Equal(t, int64(5), sy.cursor)
}

// The safety net: a cursor at or below the purge watermark means deletions may
// have happened whose tombstones are gone, so the only safe response is a full
// read.
func TestSyncerEscalatesWhenCursorAtOrBelowWatermark(t *testing.T) {
	for _, tc := range []struct {
		name              string
		cursor, watermark int64
		wantReset         bool
	}{
		{"cursor above watermark uses delta", 10, 5, false},
		// Equal is safe: the watermark is the highest version whose tombstones may
		// have been purged, and a cursor at that version has already seen them.
		// This is also the steady state, since the retention job sets the watermark
		// to the fleet-minimum applied version — resetting here would make every
		// caught-up relay re-read the whole table on every tick.
		{"cursor equal to watermark uses delta", 10, 10, false},
		{"cursor below watermark resets", 10, 20, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeReader{version: 30, all: Delta{Version: 30}}
			sy, _ := newTestSyncer(t, r)
			sy.cursor = tc.cursor
			r.purgedBelow = tc.watermark

			require.NoError(t, sy.syncOnce(context.Background()))
			if tc.wantReset {
				require.Equal(t, 1, r.allCalls, "must escalate to a full read")
				require.Equal(t, 0, r.deltaCalls)
			} else {
				require.Equal(t, 0, r.allCalls)
				require.Equal(t, 1, r.deltaCalls)
			}
		})
	}
}

// If purging happens between the version check and the row read, the watermark
// seen alongside the rows must still trigger an escalation.
func TestSyncerEscalatesOnWatermarkRaceMidSync(t *testing.T) {
	r := &racingReader{fakeReader: fakeReader{version: 30, all: Delta{Version: 30}}}
	sy, _ := newTestSyncer(t, &r.fakeReader)
	sy.cursor = 10

	// The version check sees a safe watermark; the row read sees a moved one.
	r.purgedBelow = 5
	r.deltas = map[int64]Delta{
		10: {Version: 30, PurgedBelow: 25},
	}

	// Drive the sync through a reader whose delta reports the later watermark.
	sy.reader = r
	require.NoError(t, sy.syncOnce(context.Background()))
	require.Equal(t, 1, r.allCalls,
		"a watermark that moves mid-sync must still escalate")
}

// racingReader returns a delta whose watermark differs from the version check's.
type racingReader struct {
	fakeReader
}

func (r *racingReader) ReadDelta(ctx context.Context, cursor int64) (Delta, error) {
	r.deltaCalls++
	d := r.deltas[cursor]
	return d, nil
}

// A database whose version is behind our cursor cannot be the one we synced from.
func TestSyncerEscalatesWhenDatabaseIsBehindCursor(t *testing.T) {
	r := &fakeReader{version: 3, all: Delta{Version: 3}}
	sy, _ := newTestSyncer(t, r)
	sy.cursor = 99

	require.NoError(t, sy.syncOnce(context.Background()))
	require.Equal(t, 1, r.allCalls)
	require.Equal(t, int64(3), sy.cursor)
}

// A failure must leave the previous snapshot serving and not advance the cursor.
func TestSyncerFailureKeepsPreviousSnapshot(t *testing.T) {
	r := &fakeReader{
		version: 5,
		all: Delta{
			Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), Host: "10.0.0.9"}},
			Version: 5,
		},
	}
	sy, published := newTestSyncer(t, r)
	require.NoError(t, sy.syncOnce(context.Background()))
	good := published()
	require.Equal(t, 1, good.Rules.Len())

	r.version = 9
	r.deltaErr = errors.New("connection reset")

	require.Error(t, sy.syncOnce(context.Background()))
	require.Same(t, good, published(), "the previous snapshot must keep serving")
	require.Equal(t, int64(5), sy.cursor, "a failed sync must not advance the cursor")
	require.Equal(t, 1, sy.failures)

	// Recovery clears the failure count.
	r.deltaErr = nil
	r.deltas = map[int64]Delta{
		5: {Rules: []Rule{{ID: 2, Prefix: cidr(t, "10.3.0.0/16"), Host: "10.0.0.8"}}, Version: 9},
	}
	require.NoError(t, sy.syncOnce(context.Background()))
	require.Equal(t, 0, sy.failures)
	require.Equal(t, int64(9), sy.cursor)
	require.Equal(t, 2, published().Rules.Len())
}

// An unreadable version is a retryable failure, not a reason to attempt a full
// read that would fail the same way.
func TestSyncerVersionErrorDoesNotEscalate(t *testing.T) {
	r := &fakeReader{version: 5, all: Delta{Version: 5}}
	sy, _ := newTestSyncer(t, r)
	sy.cursor = 5
	r.versionErr = errors.New("server closed the connection")

	require.Error(t, sy.syncOnce(context.Background()))
	require.Equal(t, 0, r.allCalls, "a dead connection is retried, not escalated")
}

func TestSyncerMetricsReflectAppliedOnly(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg, "relay-test", 4)

	r := &fakeReader{version: 5, all: Delta{Version: 5}}
	var published *Snapshot
	o, err := Options{
		Family: 4, DSN: "unused", RelayID: "relay-test",
		SnapshotPath: filepath.Join(t.TempDir(), "snap.json"),
		Metrics:      m,
	}.withDefaults()
	require.NoError(t, err)
	sy := newSyncer(o, r, func(s *Snapshot) { published = s })

	require.NoError(t, sy.syncOnce(context.Background()))
	require.NotNil(t, published)
	require.Equal(t, 5.0, testutil.ToFloat64(m.appliedVersion))
	require.Equal(t, 1.0, testutil.ToFloat64(m.lastSyncReset))

	r.version = 7
	r.deltaErr = errors.New("boom")
	require.Error(t, sy.syncOnce(context.Background()))
	require.Equal(t, 5.0, testutil.ToFloat64(m.appliedVersion),
		"the applied version must not follow a failed fetch")
	require.Equal(t, 1.0, testutil.ToFloat64(m.consecutiveFail))
}

// A restart during an outage must come back serving the snapshot, including the
// backend inventory.
func TestSyncerRestoreFromSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.json")
	require.NoError(t, writeSnapshot(path, newSnapFile(4, 42, 7, Delta{
		Servers: []Server{{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable}},
		Tiers:   []Tier{{ID: 10, Name: "edge", Family: 4}},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 1}},
		Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), TierID: 10}},
	})))

	o, err := Options{
		Family: 4, DSN: "unused", SnapshotPath: path, RelayID: "relay-test",
	}.withDefaults()
	require.NoError(t, err)

	var published *Snapshot
	sy := newSyncer(o, &fakeReader{}, func(s *Snapshot) { published = s })

	require.True(t, sy.restoreFromSnapshot())
	require.Equal(t, int64(42), sy.cursor)
	require.Equal(t, int64(7), sy.purgedBelow)
	require.True(t, sy.fromSnapshot)
	require.NotNil(t, published)
	require.Equal(t, 1, published.Rules.Len())
	require.Len(t, published.Stable, 1)
}

func TestSyncerRestoreReportsNoSnapshot(t *testing.T) {
	o, err := Options{
		Family: 4, DSN: "unused", RelayID: "relay-test",
		SnapshotPath: filepath.Join(t.TempDir(), "absent.json"),
	}.withDefaults()
	require.NoError(t, err)

	sy := newSyncer(o, &fakeReader{}, func(*Snapshot) {})
	require.False(t, sy.restoreFromSnapshot())
	require.Zero(t, sy.cursor)
}

// The persisted snapshot must reflect deltas, so a restart resumes from the last
// applied state rather than the last full read.
func TestSyncerPersistsMergedStateAfterDelta(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.json")
	r := &fakeReader{
		version: 5,
		all: Delta{
			Servers: []Server{{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable}},
			Tiers:   []Tier{{ID: 10, Name: "edge", Family: 4}},
			Members: []Member{{ID: 100, TierID: 10, ServerID: 1}},
			Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.0.0/16"), TierID: 10}},
			Version: 5,
		},
	}
	o, err := Options{
		Family: 4, DSN: "unused", SnapshotPath: path, RelayID: "relay-test",
	}.withDefaults()
	require.NoError(t, err)
	sy := newSyncer(o, r, func(*Snapshot) {})

	require.NoError(t, sy.syncOnce(context.Background()))

	// A delta that adds one rule and deletes the original.
	r.version = 6
	r.deltas = map[int64]Delta{
		5: {
			Rules: []Rule{
				{ID: 1, Prefix: cidr(t, "10.1.0.0/16"), TierID: 10, Deleted: true},
				{ID: 2, Prefix: cidr(t, "10.2.0.0/16"), TierID: 10},
			},
			Version: 6,
		},
	}
	require.NoError(t, sy.syncOnce(context.Background()))

	file, err := loadSnapshot(path, 4)
	require.NoError(t, err)
	require.Equal(t, int64(6), file.Cursor)
	require.Len(t, file.Rules, 1, "the deleted rule must not be persisted")
	require.Equal(t, "10.2.0.0/16", file.Rules[0].Prefix)
	require.Len(t, file.Servers, 1, "inventory carried through the delta")
}

func TestMergeRows(t *testing.T) {
	key := func(s Server) (int64, bool) { return s.ID, s.Deleted }

	rows := []Server{{ID: 1, Host: "a"}, {ID: 2, Host: "b"}}

	t.Run("no changes returns input", func(t *testing.T) {
		require.Equal(t, rows, mergeRows(rows, nil, key))
	})

	t.Run("update in place preserves order", func(t *testing.T) {
		out := mergeRows(rows, []Server{{ID: 1, Host: "a2"}}, key)
		require.Len(t, out, 2)
		require.Equal(t, "a2", out[0].Host)
		require.Equal(t, "b", out[1].Host)
	})

	t.Run("append new", func(t *testing.T) {
		out := mergeRows(rows, []Server{{ID: 3, Host: "c"}}, key)
		require.Len(t, out, 3)
		require.Equal(t, "c", out[2].Host)
	})

	t.Run("tombstone removes", func(t *testing.T) {
		out := mergeRows(rows, []Server{{ID: 1, Deleted: true}}, key)
		require.Len(t, out, 1)
		require.Equal(t, int64(2), out[0].ID)
	})

	t.Run("add then delete in one batch nets nothing", func(t *testing.T) {
		out := mergeRows(nil, []Server{{ID: 9, Host: "x"}, {ID: 9, Deleted: true}}, key)
		require.Empty(t, out)
	})

	t.Run("delete then re-add keeps the new row", func(t *testing.T) {
		out := mergeRows(rows, []Server{{ID: 1, Deleted: true}, {ID: 1, Host: "a3"}}, key)
		require.Len(t, out, 2)
		byID := map[int64]Server{}
		for _, s := range out {
			byID[s.ID] = s
		}
		require.Equal(t, "a3", byID[1].Host)
	})
}

func TestBackoffGrowsAndCaps(t *testing.T) {
	const max = 30 * time.Second

	// Jitter makes this a range check rather than an equality one.
	first := backoff(1, max)
	require.GreaterOrEqual(t, first, 500*time.Millisecond)
	require.LessOrEqual(t, first, time.Second)

	require.LessOrEqual(t, backoff(100, max), max, "backoff must never exceed the cap")
	require.GreaterOrEqual(t, backoff(100, max), max/2)

	// A nonsensical attempt number must still produce a usable delay.
	require.Positive(t, backoff(0, max))
	require.Positive(t, backoff(-5, max))
}

func TestNextAttemptResetsOnlyAfterAWorkingSession(t *testing.T) {
	const threshold = 30 * time.Second

	cases := []struct {
		name    string
		attempt int
		session time.Duration
		want    int
	}{
		{"instant failure ratchets", 3, 0, 4},
		{"short session ratchets", 3, threshold - time.Millisecond, 4},
		{"session at the threshold resets", 3, threshold, 1},
		{"long session resets", 9, 30 * time.Minute, 1},
		{"first failure of a fresh process", 0, time.Millisecond, 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, nextAttempt(tc.attempt, tc.session, threshold))
		})
	}
}

func TestOptionsValidation(t *testing.T) {
	base := Options{Family: 4, DSN: "postgres://x", SnapshotPath: "/tmp/s.json"}

	t.Run("defaults applied", func(t *testing.T) {
		o, err := base.withDefaults()
		require.NoError(t, err)
		require.Equal(t, DefaultCoalesce, o.Coalesce)
		require.Equal(t, DefaultResync, o.Resync)
		require.Equal(t, DefaultMaxBackoff, o.MaxBackoff)
		require.Equal(t, DefaultListenPing, o.ListenPing)
		require.NotEmpty(t, o.RelayID, "relay id defaults to the hostname")
	})

	t.Run("family required", func(t *testing.T) {
		o := base
		o.Family = 5
		_, err := o.withDefaults()
		require.Error(t, err)
	})

	t.Run("dsn required", func(t *testing.T) {
		o := base
		o.DSN = ""
		_, err := o.withDefaults()
		require.Error(t, err)
	})

	t.Run("snapshot path required", func(t *testing.T) {
		o := base
		o.SnapshotPath = ""
		_, err := o.withDefaults()
		require.Error(t, err)
	})
}
