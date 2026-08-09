/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A snapshot cannot be written under a path whose parent is a regular file. The
// error must be reported, not panic.
func TestWriteSnapshotFailsWhenParentIsAFile(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("not a directory"), 0o600))

	err := writeSnapshot(filepath.Join(blocker, "snap.json"), newSnapFile(4, 1, 0, Delta{}))
	require.Error(t, err)
}

// A failure to persist the snapshot must not stop the relay serving state it has
// already applied — the file is a convenience for the next start, not the source
// of truth.
func TestSyncSucceedsEvenIfSnapshotCannotBePersisted(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	require.NoError(t, os.WriteFile(blocker, []byte("not a directory"), 0o600))

	o, err := Options{
		Family:       4,
		DSN:          "unused",
		SnapshotPath: filepath.Join(blocker, "snap.json"),
		RelayID:      "relay-test",
	}.withDefaults()
	require.NoError(t, err)

	r := &fakeReader{
		version: 5,
		all: Delta{
			Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.0.0/16"), Host: "10.0.0.9"}},
			Version: 5,
		},
	}

	var published *Snapshot
	sy := newSyncer(o, r, func(s *Snapshot) { published = s })

	require.NoError(t, sy.syncOnce(context.Background()),
		"an unwritable snapshot must not fail the sync")
	require.NotNil(t, published)
	require.Equal(t, 1, published.Rules.Len())
	require.Equal(t, int64(5), sy.cursor)
}

// A corrupt snapshot must be ignored, leaving the cursor at zero so the next sync
// re-reads everything rather than trusting a value it could not parse.
func TestRestoreIgnoresCorruptSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.json")
	require.NoError(t, os.WriteFile(path, []byte("{ not json"), 0o600))

	o, err := Options{
		Family: 4, DSN: "unused", SnapshotPath: path, RelayID: "relay-test",
	}.withDefaults()
	require.NoError(t, err)

	sy := newSyncer(o, &fakeReader{}, func(*Snapshot) {})
	require.False(t, sy.restoreFromSnapshot())
	require.Zero(t, sy.cursor, "an unusable snapshot must not leave a cursor behind")
}

// A structurally valid snapshot holding an unusable prefix must also be rejected,
// because a hand-edited file must not be able to change routing.
func TestRestoreIgnoresSnapshotWithBadPrefix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.json")
	body, err := json.Marshal(snapFile{
		FormatVersion: snapFormatVersion,
		Cursor:        9,
		Family:        4,
		Rules:         []ruleJSON{{ID: 1, Prefix: "10.1.2.99/24", Host: "10.0.0.1"}},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, body, 0o600))

	o, err := Options{
		Family: 4, DSN: "unused", SnapshotPath: path, RelayID: "relay-test",
	}.withDefaults()
	require.NoError(t, err)

	sy := newSyncer(o, &fakeReader{}, func(*Snapshot) {})
	require.False(t, sy.restoreFromSnapshot())
	require.Zero(t, sy.cursor)
}

// After ignoring a bad snapshot the next sync must read everything, which is what
// turns an unreadable file into a recoverable state rather than a stuck relay.
func TestBadSnapshotLeadsToFullRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snap.json")
	require.NoError(t, os.WriteFile(path, []byte("garbage"), 0o600))

	o, err := Options{
		Family: 4, DSN: "unused", SnapshotPath: path, RelayID: "relay-test",
	}.withDefaults()
	require.NoError(t, err)

	r := &fakeReader{
		version: 4,
		all: Delta{
			Rules:   []Rule{{ID: 1, Prefix: cidr(t, "10.1.0.0/16"), Host: "10.0.0.9"}},
			Version: 4,
		},
	}
	sy := newSyncer(o, r, func(*Snapshot) {})

	require.False(t, sy.restoreFromSnapshot())
	require.NoError(t, sy.syncOnce(context.Background()))
	require.Equal(t, 1, r.allCalls, "a discarded snapshot must escalate to a full read")
	require.Equal(t, int64(4), sy.cursor)
}

// A full read that itself fails must leave the cursor alone so the next attempt
// tries again rather than assuming success.
func TestResetFailureLeavesCursorUntouched(t *testing.T) {
	o, err := Options{
		Family: 4, DSN: "unused", RelayID: "relay-test",
		SnapshotPath: filepath.Join(t.TempDir(), "snap.json"),
	}.withDefaults()
	require.NoError(t, err)

	r := &fakeReader{allErr: context.DeadlineExceeded}
	sy := newSyncer(o, r, func(*Snapshot) {})

	require.Error(t, sy.syncOnce(context.Background()))
	require.Zero(t, sy.cursor)
	require.Equal(t, 1, sy.failures)
}

// The store's batching loop must stop promptly when its context is cancelled, so
// Close does not hang.
func TestStoreRunStopsOnContextCancel(t *testing.T) {
	o, err := Options{
		Family: 4, DSN: "unused", RelayID: "relay-test",
		SnapshotPath: filepath.Join(t.TempDir(), "snap.json"),
		Coalesce:     10 * time.Millisecond,
		Resync:       10 * time.Millisecond,
	}.withDefaults()
	require.NoError(t, err)

	s := &Store{opts: o, notify: make(chan struct{}, 1)}
	s.sync = newSyncer(o, &fakeReader{version: 1, all: Delta{Version: 1}}, s.publish)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.run(ctx) }()

	// Let the backstop fire at least once, then stop.
	time.Sleep(50 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return after its context was cancelled")
	}
	require.NotNil(t, s.Current(), "the backstop should have published a snapshot")
}

// A notification must trigger exactly one sync per batching window, not one per
// notification.
func TestStoreRunCoalescesNotifications(t *testing.T) {
	o, err := Options{
		Family: 4, DSN: "unused", RelayID: "relay-test",
		SnapshotPath: filepath.Join(t.TempDir(), "snap.json"),
		Coalesce:     30 * time.Millisecond,
		Resync:       time.Hour, // keep the backstop out of this test
	}.withDefaults()
	require.NoError(t, err)

	r := &countingReader{fakeReader: fakeReader{version: 1, all: Delta{Version: 1}}}
	s := &Store{opts: o, notify: make(chan struct{}, 1)}
	s.sync = newSyncer(o, r, s.publish)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.run(ctx)

	// Many notifications inside one window.
	for range 20 {
		s.wake()
	}
	time.Sleep(120 * time.Millisecond)
	cancel()

	require.LessOrEqual(t, r.syncs(), 4,
		"twenty notifications in one window must not cause twenty syncs")
	require.GreaterOrEqual(t, r.syncs(), 1, "but at least one sync must happen")
}

// wake must never block, even when a sync is already pending, or the notification
// reader would stall behind the batching loop.
func TestWakeNeverBlocks(t *testing.T) {
	s := &Store{notify: make(chan struct{}, 1)}
	for range 100 {
		s.wake()
	}
	require.Len(t, s.notify, 1, "the pending flag collapses repeated wakes")
}

// countingReader counts reads with an atomic, since the sync loop runs on its own
// goroutine while the test observes the count.
type countingReader struct {
	fakeReader
	reads atomic.Int64
}

func (c *countingReader) ReadAll(ctx context.Context) (Delta, error) {
	c.reads.Add(1)
	return c.fakeReader.ReadAll(ctx)
}

func (c *countingReader) ReadDelta(ctx context.Context, cursor int64) (Delta, error) {
	c.reads.Add(1)
	return c.fakeReader.ReadDelta(ctx, cursor)
}

func (c *countingReader) syncs() int { return int(c.reads.Load()) }
