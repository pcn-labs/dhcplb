/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// sampleDelta returns live state worth persisting.
func sampleDelta(t *testing.T) Delta {
	t.Helper()
	return Delta{
		Servers: []Server{{ID: 1, Host: "10.0.0.1", Family: 4, Pool: PoolStable}},
		Tiers:   []Tier{{ID: 10, Name: "edge", Family: 4}},
		Members: []Member{{ID: 100, TierID: 10, ServerID: 1}},
		Rules: []Rule{
			{ID: 1, Prefix: cidr(t, "10.1.2.0/24"), TierID: 10},
			{
				ID: 2, Prefix: cidr(t, "10.2.0.0/16"), Host: "10.0.0.9",
				ExpiresAt: time.Date(2027, 5, 6, 14, 0, 0, 0, time.UTC), HasExpiry: true,
			},
		},
		Version:     42,
		PurgedBelow: 7,
	}
}

func TestSnapshotRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.json")

	in := newSnapFile(4, 42, 7, sampleDelta(t))
	require.NoError(t, writeSnapshot(path, in))

	out, err := loadSnapshot(path, 4)
	require.NoError(t, err)
	require.Equal(t, int64(42), out.Cursor)
	require.Equal(t, int64(7), out.PurgedBelow)
	require.Len(t, out.Rules, 2)

	d, err := out.delta()
	require.NoError(t, err)
	require.Len(t, d.Rules, 2)
	require.Equal(t, "10.1.2.0/24", d.Rules[0].Prefix.String())
	require.True(t, d.Rules[1].HasExpiry)
	require.True(t, d.Rules[1].ExpiresAt.Equal(time.Date(2027, 5, 6, 14, 0, 0, 0, time.UTC)))

	// The persisted state must be enough to rebuild a serving index with no
	// database at all.
	ix := newRebuildIndex(4)
	snap, err := ix.Reset(d)
	require.NoError(t, err)
	require.Equal(t, 2, snap.Rules.Len())
	require.Len(t, snap.Stable, 1, "the backend inventory survives a restart")
}

func TestSnapshotFileMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.json")
	require.NoError(t, writeSnapshot(path, newSnapFile(4, 1, 0, sampleDelta(t))))

	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestSnapshotCreatesMissingDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "deeper", "snap.json")
	require.NoError(t, writeSnapshot(path, newSnapFile(4, 1, 0, sampleDelta(t))))

	_, err := loadSnapshot(path, 4)
	require.NoError(t, err)
}

// A write must leave no temporary files behind, or a snapshot directory would
// accumulate one per sync.
func TestSnapshotLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snap.json")
	for range 3 {
		require.NoError(t, writeSnapshot(path, newSnapFile(4, 1, 0, sampleDelta(t))))
	}

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "only the snapshot itself should remain")
	require.Equal(t, "snap.json", entries[0].Name())
}

// Every unusable-snapshot case must be reported as errNoSnapshot, because the
// caller's response is the same for all of them: distrust the cursor and read
// everything.
func TestUnusableSnapshotsAreAllErrNoSnapshot(t *testing.T) {
	dir := t.TempDir()

	t.Run("missing file", func(t *testing.T) {
		_, err := loadSnapshot(filepath.Join(dir, "absent.json"), 4)
		require.ErrorIs(t, err, errNoSnapshot)
	})

	t.Run("empty path", func(t *testing.T) {
		_, err := loadSnapshot("", 4)
		require.ErrorIs(t, err, errNoSnapshot)
	})

	t.Run("corrupt json", func(t *testing.T) {
		p := filepath.Join(dir, "corrupt.json")
		require.NoError(t, os.WriteFile(p, []byte("{not json"), 0o600))
		_, err := loadSnapshot(p, 4)
		require.ErrorIs(t, err, errNoSnapshot)
	})

	t.Run("truncated json", func(t *testing.T) {
		p := filepath.Join(dir, "truncated.json")
		require.NoError(t, os.WriteFile(p, []byte(`{"format_version":1,"cur`), 0o600))
		_, err := loadSnapshot(p, 4)
		require.ErrorIs(t, err, errNoSnapshot)
	})

	t.Run("wrong format version", func(t *testing.T) {
		p := filepath.Join(dir, "oldformat.json")
		body, err := json.Marshal(snapFile{FormatVersion: 99, Cursor: 5, Family: 4})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(p, body, 0o600))

		_, err = loadSnapshot(p, 4)
		require.ErrorIs(t, err, errNoSnapshot)
	})

	t.Run("wrong family", func(t *testing.T) {
		p := filepath.Join(dir, "v6.json")
		require.NoError(t, writeSnapshot(p, newSnapFile(6, 5, 0, Delta{})))

		_, err := loadSnapshot(p, 4)
		require.ErrorIs(t, err, errNoSnapshot,
			"a v6 snapshot must not be loaded by a v4 relay")
	})

	t.Run("zero cursor", func(t *testing.T) {
		p := filepath.Join(dir, "zero.json")
		require.NoError(t, writeSnapshot(p, newSnapFile(4, 0, 0, Delta{})))

		_, err := loadSnapshot(p, 4)
		require.ErrorIs(t, err, errNoSnapshot,
			"a cursor of zero cannot be caught up from, so it is no better than absent")
	})
}

func TestWriteSnapshotRejectsEmptyPath(t *testing.T) {
	require.Error(t, writeSnapshot("", newSnapFile(4, 1, 0, Delta{})))
}

// A snapshot holding a prefix with host bits set must be rejected rather than
// silently normalised, so a hand-edited file cannot change routing.
func TestSnapshotRejectsPrefixWithHostBits(t *testing.T) {
	s := snapFile{
		FormatVersion: snapFormatVersion,
		Cursor:        1,
		Family:        4,
		Rules:         []ruleJSON{{ID: 1, Prefix: "10.1.2.99/24", Host: "10.0.0.1"}},
	}
	_, err := s.delta()
	require.Error(t, err)
	require.Contains(t, err.Error(), "bits set to the right of the mask")
}

func TestSnapshotRejectsUnparseablePrefix(t *testing.T) {
	s := snapFile{
		FormatVersion: snapFormatVersion,
		Cursor:        1,
		Family:        4,
		Rules:         []ruleJSON{{ID: 1, Prefix: "not-a-cidr", Host: "10.0.0.1"}},
	}
	_, err := s.delta()
	require.Error(t, err)
}

// Rules with no prefix are dropped on write rather than producing an entry that
// fails to load later.
func TestNewSnapFileSkipsRulesWithoutPrefix(t *testing.T) {
	s := newSnapFile(4, 1, 0, Delta{Rules: []Rule{{ID: 1, Prefix: nil, Host: "10.0.0.1"}}})
	require.Empty(t, s.Rules)
}

func TestSnapshotRoundTripsTierMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.json")
	d := sampleDelta(t)
	d.Tiers[0].Mode = TierModeFanOut
	d.Tiers[0].AllDown = "fallthrough"
	require.NoError(t, writeSnapshot(path, newSnapFile(4, 42, 7, d)))

	out, err := loadSnapshot(path, 4)
	require.NoError(t, err)
	got, err := out.delta()
	require.NoError(t, err)
	require.Equal(t, TierModeFanOut, got.Tiers[0].Mode)
	require.Equal(t, "fallthrough", got.Tiers[0].AllDown)
}

// No production snapshots exist, so a format-1 file is simply absent.
func TestFormatOneSnapshotIsAbsent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.json")
	body, err := json.Marshal(snapFile{FormatVersion: 1, Cursor: 5, Family: 4})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, body, 0o600))
	_, err = loadSnapshot(path, 4)
	require.ErrorIs(t, err, errNoSnapshot)
}
