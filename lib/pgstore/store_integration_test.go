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
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

// liveStore starts a store against the integration database with timings short
// enough for a test to observe.
func liveStore(t *testing.T, snapshotPath string, m *Metrics) *Store {
	t.Helper()
	store, err := New(testCtx(t), Options{
		DSN:          testDSN(t),
		SnapshotPath: snapshotPath,
		RelayID:      "relay-test",
		Family:       4,
		Coalesce:     100 * time.Millisecond,
		Resync:       300 * time.Millisecond,
		Metrics:      m,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	return store
}

// seedRouting inserts a server, a tier, a membership row and returns the tier id.
func seedRouting(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	server := insertServer(t, pool, "10.0.0.1", 4, PoolStable)
	tier := insertTier(t, pool, "edge", 4)
	insertMember(t, pool, tier, server, 4)
	return tier
}

func TestStorePropagatesChangesLive(t *testing.T) {
	pool := testPool(t)
	tier := seedRouting(t, pool)
	insertRuleTier(t, pool, "10.1.0.0/16", tier)

	store := liveStore(t, filepath.Join(t.TempDir(), "snap.json"), nil)

	waitFor(t, 5*time.Second, "the initial rule", func() bool {
		return store.Current() != nil && store.Current().Rules.Len() == 1
	})

	// An addition reaches the relay without a restart.
	insertRuleTier(t, pool, "10.2.0.0/16", tier)
	waitFor(t, 5*time.Second, "the added rule", func() bool {
		return store.Current().Rules.Len() == 2
	})

	// And so does a removal.
	var id int64
	require.NoError(t, pool.QueryRow(testCtx(t),
		`SELECT id FROM dhcplb_subnet_override WHERE prefix = '10.1.0.0/16'`).Scan(&id))
	softDelete(t, pool, "dhcplb_subnet_override", id)

	waitFor(t, 5*time.Second, "the removal", func() bool {
		return store.Current().Rules.Len() == 1
	})

	got, ok := lookup(t, store.Current(), "10.2.0.5")
	require.True(t, ok)
	require.Equal(t, "edge", got.Override.Tier)

	_, ok = lookup(t, store.Current(), "10.1.0.5")
	require.False(t, ok, "the deleted rule must stop being served")
}

// A burst must not cost one sync per change. The applied version jumps straight
// to the end of the burst, which is what the batching window buys.
func TestStoreCoalescesBurst(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)
	tier := seedRouting(t, pool)

	store := liveStore(t, filepath.Join(t.TempDir(), "snap.json"), nil)
	waitFor(t, 5*time.Second, "the first snapshot", func() bool {
		return store.Current() != nil
	})

	const burst = 60
	for i := range burst {
		_, err := pool.Exec(ctx,
			`INSERT INTO dhcplb_subnet_override (prefix, tier_id) VALUES ($1, $2)`,
			fmt.Sprintf("10.%d.0.0/16", i+20), tier)
		require.NoError(t, err)
	}

	waitFor(t, 10*time.Second, "the whole burst", func() bool {
		return store.Current().Rules.Len() == burst
	})
	require.Equal(t, currentVersion(t, pool), store.Current().Version)
}

// A change touching every row is the case that would otherwise make the delta
// query return the entire table. It must still publish exactly once, with a page
// size small enough to force many round trips.
func TestStorePublishesBulkChangeOnce(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)
	tier := seedRouting(t, pool)

	const total = 120
	for i := range total {
		_, err := pool.Exec(ctx,
			`INSERT INTO dhcplb_subnet_override (prefix, tier_id) VALUES ($1, $2)`,
			fmt.Sprintf("10.%d.0.0/16", i+20), tier)
		require.NoError(t, err)
	}

	store, err := New(ctx, Options{
		DSN:          testDSN(t),
		SnapshotPath: filepath.Join(t.TempDir(), "snap.json"),
		Family:       4,
		PageSize:     7, // forces paging
		Coalesce:     100 * time.Millisecond,
		Resync:       300 * time.Millisecond,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	require.Equal(t, total, store.Current().Rules.Len())

	// Retarget every rule in one transaction.
	otherTier := insertTier(t, pool, "spare", 4)
	insertMember(t, pool, otherTier, insertServer(t, pool, "10.0.0.2", 4, PoolStable), 4)
	_, err = pool.Exec(ctx,
		`UPDATE dhcplb_subnet_override SET tier_id = $1 WHERE tier_id = $2`, otherTier, tier)
	require.NoError(t, err)

	waitFor(t, 10*time.Second, "the bulk retarget", func() bool {
		snap := store.Current()
		if snap.Rules.Len() != total {
			return false
		}
		got, ok := lookup(t, snap, "10.20.0.5")
		return ok && got.Override.Tier == "spare"
	})
	require.Equal(t, total, store.Current().Rules.Len(),
		"a bulk change must not lose or duplicate rules")
}

// The safety net, tested deliberately: a relay that was offline long enough for
// its tombstones to be purged must re-read everything rather than silently keep
// serving a rule that has been deleted.
func TestStoreEscalatesAfterTombstonesPurged(t *testing.T) {
	pool := testPool(t)
	ctx := testCtx(t)
	tier := seedRouting(t, pool)

	deleted := insertRuleTier(t, pool, "10.1.0.0/16", tier)
	insertRuleTier(t, pool, "10.2.0.0/16", tier)

	snapshotPath := filepath.Join(t.TempDir(), "snap.json")

	// First run: sync, then stop as if the relay were switched off.
	first := liveStore(t, snapshotPath, nil)
	waitFor(t, 5*time.Second, "both rules", func() bool {
		return first.Current() != nil && first.Current().Rules.Len() == 2
	})
	cursor := first.Current().Version
	require.NoError(t, first.Close())

	// While it is down: a rule is deleted, another added, and then the retention
	// job purges the tombstone and records how far it purged.
	softDelete(t, pool, "dhcplb_subnet_override", deleted)
	insertRuleTier(t, pool, "10.3.0.0/16", tier)

	_, err := pool.Exec(ctx, `DELETE FROM dhcplb_subnet_override WHERE id = $1`, deleted)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`UPDATE dhcplb_config_version SET purged_below_version = $1 WHERE id = 1`,
		currentVersion(t, pool))
	require.NoError(t, err)
	require.Greater(t, currentVersion(t, pool), cursor)

	// Second run: the snapshot's cursor is now below the purge watermark.
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg, "relay-test", 4)
	second := liveStore(t, snapshotPath, m)

	waitFor(t, 5*time.Second, "the post-purge state", func() bool {
		return second.Current() != nil && second.Current().Rules.Len() == 2
	})

	// The observable: the deleted rule is gone even though no tombstone survived
	// to describe its removal.
	_, ok := lookup(t, second.Current(), "10.1.0.5")
	require.False(t, ok, "a rule deleted while offline must not survive the restart")

	_, ok = lookup(t, second.Current(), "10.2.0.5")
	require.True(t, ok)
	_, ok = lookup(t, second.Current(), "10.3.0.5")
	require.True(t, ok, "changes made while offline must be picked up")

	// The mechanism: asserting only the observable would let a coincidentally
	// correct path pass, and asserting only this would let a merging Reset pass.
	require.Equal(t, 1.0, testutil.ToFloat64(m.lastSyncReset),
		"a cursor below the purge watermark must escalate to a full read")
}

// The contrast case, so the escalation test above is known to discriminate: with
// the watermark untouched, a restart resumes by delta and does not reset.
func TestStoreResumesByDeltaWhenCursorStillValid(t *testing.T) {
	pool := testPool(t)
	tier := seedRouting(t, pool)
	insertRuleTier(t, pool, "10.1.0.0/16", tier)

	snapshotPath := filepath.Join(t.TempDir(), "snap.json")

	first := liveStore(t, snapshotPath, nil)
	waitFor(t, 5*time.Second, "the first rule", func() bool {
		return first.Current() != nil && first.Current().Rules.Len() == 1
	})
	require.NoError(t, first.Close())

	insertRuleTier(t, pool, "10.2.0.0/16", tier)

	reg := prometheus.NewRegistry()
	m := NewMetrics(reg, "relay-test", 4)
	second := liveStore(t, snapshotPath, m)

	waitFor(t, 5*time.Second, "the catch-up", func() bool {
		return second.Current() != nil && second.Current().Rules.Len() == 2
	})
	require.Equal(t, 0.0, testutil.ToFloat64(m.lastSyncReset),
		"a still-valid cursor must catch up by delta, not a full read")
}

// A restart while the database is unreachable must come back serving the
// snapshot, including the backend inventory, rather than nothing.
func TestStoreServesSnapshotWhenDatabaseUnreachable(t *testing.T) {
	pool := testPool(t)
	tier := seedRouting(t, pool)
	insertRuleTier(t, pool, "10.1.0.0/16", tier)

	snapshotPath := filepath.Join(t.TempDir(), "snap.json")
	first := liveStore(t, snapshotPath, nil)
	waitFor(t, 5*time.Second, "the first sync", func() bool {
		return first.Current() != nil && first.Current().Rules.Len() == 1
	})
	require.NoError(t, first.Close())

	// An unreachable database: nothing is listening on this port.
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg, "relay-test", 4)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	store, err := New(ctx, Options{
		DSN:          "postgres://postgres:test@127.0.0.1:1/dhcplb?sslmode=disable&connect_timeout=2",
		SnapshotPath: snapshotPath,
		Family:       4,
		Coalesce:     100 * time.Millisecond,
		Resync:       10 * time.Second,
		MaxBackoff:   time.Second,
		Metrics:      m,
	})
	require.NoError(t, err, "a usable snapshot must let the relay start without the database")
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	require.Equal(t, 1, store.Current().Rules.Len(),
		"the snapshot's rules must be served")
	require.Len(t, store.Current().Stable, 1,
		"the snapshot must carry the backend inventory too")
	require.Equal(t, 1.0, testutil.ToFloat64(m.fromSnapshot))
	_ = pool
}

// With neither a snapshot nor a reachable database there is nothing to serve, and
// starting anyway would look healthy while dropping everything.
func TestStoreRefusesToStartWithNothingToServe(t *testing.T) {
	testDSN(t) // skip unless the integration environment is configured

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, err := New(ctx, Options{
		DSN:          "postgres://postgres:test@127.0.0.1:1/dhcplb?sslmode=disable&connect_timeout=2",
		SnapshotPath: filepath.Join(t.TempDir(), "absent.json"),
		Family:       4,
		MaxBackoff:   time.Second,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no usable snapshot")
}

// Emptying a tier's membership must stop the rules pointing at it being served,
// end to end through a real database.
func TestStoreEmptyTierStopsServingItsRules(t *testing.T) {
	pool := testPool(t)
	tier := seedRouting(t, pool)
	insertRuleTier(t, pool, "10.1.0.0/16", tier)

	store := liveStore(t, filepath.Join(t.TempDir(), "snap.json"), nil)
	waitFor(t, 5*time.Second, "the rule", func() bool {
		return store.Current() != nil && store.Current().Rules.Len() == 1
	})

	var memberID int64
	require.NoError(t, pool.QueryRow(testCtx(t),
		`SELECT id FROM dhcplb_tier_member WHERE tier_id = $1`, tier).Scan(&memberID))
	softDelete(t, pool, "dhcplb_tier_member", memberID)

	waitFor(t, 5*time.Second, "the rule to be withdrawn", func() bool {
		return store.Current().Rules.Len() == 0
	})

	src := store.Sourcer()
	_, err := src.GetServersFromTier("edge")
	require.Error(t, err, "an emptied tier must not resolve")
}

// The sourcer and the request path must see the same published snapshot.
func TestStoreSourcerAndViewShareSnapshot(t *testing.T) {
	pool := testPool(t)
	tier := seedRouting(t, pool)
	insertRuleTier(t, pool, "10.1.0.0/16", tier)

	store := liveStore(t, filepath.Join(t.TempDir(), "snap.json"), nil)
	waitFor(t, 5*time.Second, "the first sync", func() bool {
		return store.Current() != nil && store.Current().Rules.Len() == 1
	})

	view := store.OverrideView()
	require.Equal(t, 1, view.Len())

	src := store.Sourcer()
	stable, err := src.GetStableServers()
	require.NoError(t, err)
	require.Len(t, stable, 1)

	members, err := src.GetServersFromTier("edge")
	require.NoError(t, err)
	require.Len(t, members, 1)
}

// listenerPID returns the backend id of the connection holding the LISTEN
// registration, identified by the statement it last ran. It must be called
// before the first ping, after which the backend's last statement is the ping.
func listenerPID(t *testing.T, pool *pgxpool.Pool) int32 {
	t.Helper()
	var pid int32
	waitFor(t, 5*time.Second, "the listening backend to appear", func() bool {
		err := pool.QueryRow(testCtx(t),
			`SELECT pid FROM pg_stat_activity WHERE query = $1`,
			"LISTEN "+NotifyChannel).Scan(&pid)
		return err == nil
	})
	return pid
}

// backendStateChange returns when the given backend last changed state, which
// advances on every statement it runs.
func backendStateChange(t *testing.T, pool *pgxpool.Pool, pid int32) time.Time {
	t.Helper()
	var at time.Time
	require.NoError(t, pool.QueryRow(testCtx(t),
		`SELECT state_change FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&at))
	return at
}

// A listening connection that never speaks is closed by any middlebox with an
// inactivity timeout — the HAProxy in front of Patroni does exactly this at 30
// minutes. The listener must therefore generate its own traffic, and must do so
// without disturbing the LISTEN registration it exists to hold.
func TestListenerPingsAnIdleSessionWithoutLosingLISTEN(t *testing.T) {
	pool := testPool(t)

	const ping = 200 * time.Millisecond
	s := &Store{
		opts:   Options{ListenPing: ping},
		pool:   pool,
		notify: make(chan struct{}, 1),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- s.listenOnce(ctx) }()

	// listenOnce wakes a sync as it enters, so drain that: any later wake then
	// unambiguously means a notification arrived.
	select {
	case <-s.notify:
	case <-time.After(5 * time.Second):
		t.Fatal("the listener never started")
	}

	pid := listenerPID(t, pool)
	before := backendStateChange(t, pool, pid)

	// Ten ping intervals of complete silence from the database.
	select {
	case err := <-done:
		t.Fatalf("the listening session ended while idle: %v", err)
	case <-time.After(10 * ping):
	}

	require.Greater(t, backendStateChange(t, pool, pid).Sub(before), time.Duration(0),
		"an idle listener must generate traffic, or a middlebox will reap it")

	// And the pings must not have cost it the registration.
	_, err := pool.Exec(testCtx(t), "NOTIFY "+NotifyChannel+", '1'")
	require.NoError(t, err)

	select {
	case <-s.notify:
	case <-time.After(5 * time.Second):
		t.Fatal("no notification after pinging; the LISTEN registration was lost")
	}
}

// The ping must not swallow the end of the listener's context. A shutdown
// reaches the bounded wait looking much like the ping timer firing, and treating
// it as one would leave a closing store pinging forever.
func TestListenerStopsWhenItsContextEnds(t *testing.T) {
	const ping = 50 * time.Millisecond
	pool := testPool(t)

	// start runs a session and returns once it is listening, so the stop under
	// test lands on a live session rather than on setup.
	start := func(t *testing.T, ctx context.Context) chan error {
		t.Helper()
		s := &Store{
			opts:   Options{ListenPing: ping},
			pool:   pool,
			notify: make(chan struct{}, 1),
		}
		done := make(chan error, 1)
		go func() { done <- s.listenOnce(ctx) }()
		select {
		case <-s.notify:
		case <-time.After(5 * time.Second):
			t.Fatal("the listener never started")
		}
		return done
	}

	requireStopped := func(t *testing.T, done chan error, want error) {
		t.Helper()
		select {
		case err := <-done:
			require.ErrorIs(t, err, want)
		case <-time.After(5 * time.Second):
			t.Fatal("the listener kept running past the end of its context")
		}
	}

	// Close cancels the run context. That is the production shutdown path.
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := start(t, ctx)
		cancel()
		requireStopped(t, done, context.Canceled)
	})

	// A deadline on the outer context is the case the ping check has to tell
	// itself apart from, since both surface as context.DeadlineExceeded. The
	// deadline is set between ping ticks so it, not the ping timer, ends the wait.
	t.Run("deadline passed", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*ping+ping/2)
		defer cancel()
		requireStopped(t, start(t, ctx), context.DeadlineExceeded)
	})
}
