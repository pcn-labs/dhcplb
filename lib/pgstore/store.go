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
	"math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/glog"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	dhcplb "github.com/meta/dhcplb/lib"
)

// Default timings. The coalescing window is a fixed batching interval rather than
// an extending debounce: a sustained burst would keep pushing an extending
// debounce back indefinitely, whereas a fixed window bounds how stale routing can
// get to the window itself.
const (
	DefaultCoalesce   = 5 * time.Second
	DefaultResync     = 60 * time.Second
	DefaultMaxBackoff = 30 * time.Second
	// DefaultListenPing is how often the idle listener connection is pinged. A
	// LISTEN on a converged system carries no bytes at all, so any middlebox with
	// an inactivity timeout — an HAProxy in front of Patroni, pgbouncer, a
	// stateful firewall — will eventually close it. Five minutes sits comfortably
	// inside a conventional 30 minute timeout with room for a stricter one, and
	// costs twelve round trips an hour on a single connection.
	DefaultListenPing = 5 * time.Minute
)

// Options configures a Store.
type Options struct {
	// DSN is the PostgreSQL connection string. Multi-host DSNs with
	// target_session_attrs=read-write are the intended form under Patroni, so
	// primary discovery across a promotion is handled by the driver.
	DSN string
	// SnapshotPath is where last-known-good state is persisted. Required: without
	// it a relay restarting during an outage has nothing to serve.
	SnapshotPath string
	// RelayID labels metrics. Defaults to the hostname.
	RelayID string
	// Family is 4 or 6.
	Family int
	// PageSize bounds rows per query. Zero uses defaultPageSize.
	PageSize int
	// Coalesce, Resync, MaxBackoff and ListenPing default to the Default*
	// constants. ListenPing bounds how long the notification listener will sit
	// silent before it pings, which is what stops an idle connection being reaped
	// by a middlebox inactivity timeout.
	Coalesce   time.Duration
	Resync     time.Duration
	MaxBackoff time.Duration
	ListenPing time.Duration
	// Metrics is optional; nil disables reporting.
	Metrics *Metrics
}

// withDefaults fills in unset fields and validates the rest.
func (o Options) withDefaults() (Options, error) {
	if o.Family != 4 && o.Family != 6 {
		return o, fmt.Errorf("family must be 4 or 6, not %d", o.Family)
	}
	if o.DSN == "" {
		return o, errors.New("DSN is required")
	}
	if o.SnapshotPath == "" {
		return o, errors.New("snapshot path is required")
	}
	if o.Coalesce <= 0 {
		o.Coalesce = DefaultCoalesce
	}
	if o.Resync <= 0 {
		o.Resync = DefaultResync
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = DefaultMaxBackoff
	}
	if o.ListenPing <= 0 {
		o.ListenPing = DefaultListenPing
	}
	if o.RelayID == "" {
		host, err := os.Hostname()
		if err != nil {
			return o, fmt.Errorf("determining relay id: %w", err)
		}
		o.RelayID = host
	}
	return o, nil
}

// SchemaMissing reports whether err is PostgreSQL complaining that a table does
// not exist, which for this package means the override schema has never been
// applied.
//
// It exists because that case is otherwise indistinguishable from a connection
// problem in the startup error, and the two need completely different responses:
// one is "apply the DDL", the other is "check the network".
func SchemaMissing(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	// 42P01 is undefined_table.
	return pgErr.Code == "42P01"
}

// errSchemaUnusable marks a database whose schema this build cannot work with,
// either because it is older than required or because it was never applied. Both
// are fatal and both have the same remedy, so one sentinel covers them.
var errSchemaUnusable = errors.New("override schema is not usable by this build")

// schemaVersionReader is the read-only surface the version check needs.
type schemaVersionReader interface {
	ReadSchemaVersion(ctx context.Context) (int, error)
}

// checkSchemaVersion compares the database's recorded schema revision against
// what this build needs.
//
// A newer database is fine, so the database can be migrated before the relays are
// rolled — the usual safe order. An older one is not, because this build queries
// columns it may not have.
func checkSchemaVersion(ctx context.Context, r schemaVersionReader) error {
	version, err := r.ReadSchemaVersion(ctx)
	if err != nil {
		if SchemaMissing(err) {
			return fmt.Errorf(
				"%w: it has never been applied; apply it with "+
					"\"dhcplb -print-schema | psql <dsn>\" (underlying error: %w)",
				errSchemaUnusable, err)
		}
		return err
	}
	if version < SchemaVersion {
		return fmt.Errorf(
			"%w: database is at version %d but this build needs %d; apply the newer "+
				"schema with \"dhcplb -print-schema | psql <dsn>\"",
			errSchemaUnusable, version, SchemaVersion)
	}
	if version > SchemaVersion {
		glog.Infof("Database override schema is at version %d, newer than the %d this "+
			"build requires", version, SchemaVersion)
	}
	return nil
}

// startupError explains why the store could not start, distinguishing a database
// that cannot be reached from one that is reachable but unprovisioned.
func startupError(snapshotPath string, err error) error {
	if SchemaMissing(err) {
		return fmt.Errorf(
			"database is reachable but the dhcplb override schema is not present; "+
				"apply it with \"dhcplb -print-schema | psql <dsn>\" (underlying error: %w)",
			err)
	}
	return fmt.Errorf(
		"no usable snapshot at %s and the database could not be read: %w",
		snapshotPath, err)
}

// deltaReader is the reader surface the sync logic depends on, so the decision
// logic can be exercised without a database.
type deltaReader interface {
	ReadDelta(ctx context.Context, cursor int64) (Delta, error)
	ReadAll(ctx context.Context) (Delta, error)
	ReadVersion(ctx context.Context) (version, purgedBelow int64, err error)
}

// Store keeps the published snapshot in step with the database.
type Store struct {
	opts   Options
	pool   *pgxpool.Pool
	sync   *syncer
	notify chan struct{}

	published atomic.Pointer[Snapshot]

	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed sync.Once
}

// New connects, restores any on-disk snapshot, performs the first sync and starts
// following changes.
//
// It fails only when there is nothing to serve at all: no usable snapshot and no
// reachable database. Serving with an empty backend inventory would be worse than
// refusing to start, because it looks healthy while dropping everything.
func New(ctx context.Context, o Options) (*Store, error) {
	o, err := o.withDefaults()
	if err != nil {
		return nil, err
	}

	pool, err := pgxpool.New(ctx, o.DSN)
	if err != nil {
		return nil, fmt.Errorf("configuring database pool: %w", err)
	}

	s := &Store{
		opts:   o,
		pool:   pool,
		notify: make(chan struct{}, 1),
	}
	s.sync = newSyncer(o, newReader(pool, o.Family, o.PageSize), s.publish)

	// Serve the snapshot first so the relay is useful before the database is
	// reachable.
	restored := s.sync.restoreFromSnapshot()

	// A schema too old to satisfy this build is fatal whether or not a snapshot
	// exists: the relay would never sync again and would serve quietly staler
	// rules for as long as it ran.
	if err := checkSchemaVersion(ctx, newReader(pool, o.Family, o.PageSize)); err != nil {
		if errors.Is(err, errSchemaUnusable) {
			pool.Close()
			return nil, err
		}
		// Anything else here is a read failure, handled by the sync below.
		glog.Errorf("Could not verify the override schema version: %s", err)
	}

	if err := s.sync.syncOnce(ctx); err != nil {
		if !restored {
			pool.Close()
			return nil, startupError(o.SnapshotPath, err)
		}
		glog.Errorf("Initial sync failed, serving snapshot state meanwhile: %s", err)
		if SchemaMissing(err) {
			glog.Errorf("The override schema is not present in the database. " +
				"Apply it with: dhcplb -print-schema | psql <dsn>")
		}
	}

	runCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.wg.Add(2)
	go func() { defer s.wg.Done(); s.listen(runCtx) }()
	go func() { defer s.wg.Done(); s.run(runCtx) }()

	return s, nil
}

// Current returns the published snapshot, or nil before the first successful
// build.
func (s *Store) Current() *Snapshot { return s.published.Load() }

// OverrideView returns the request path's handle on the subnet override table.
func (s *Store) OverrideView() dhcplb.SubnetOverrideSource {
	return &overrideView{current: s.Current}
}

// Sourcer returns a DHCPServerSourcer backed by the published snapshot.
func (s *Store) Sourcer() dhcplb.DHCPServerSourcer {
	return newSourcer(s.Current)
}

// Close stops following changes and releases the connection pool.
func (s *Store) Close() error {
	s.closed.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		s.wg.Wait()
		s.pool.Close()
	})
	return nil
}

// publish installs a new snapshot for the request path to read.
func (s *Store) publish(snap *Snapshot) { s.published.Store(snap) }

// run drives batching. Notifications set a pending flag and the fixed-interval
// tick does the work, so a burst of a thousand changes costs one sync rather than
// a thousand. The backstop runs regardless of notifications, which is what makes a
// dropped LISTEN a latency problem rather than a correctness one.
func (s *Store) run(ctx context.Context) {
	batch := time.NewTicker(s.opts.Coalesce)
	defer batch.Stop()
	backstop := time.NewTicker(s.opts.Resync)
	defer backstop.Stop()

	pending := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.notify:
			pending = true
		case <-batch.C:
			if !pending {
				continue
			}
			pending = false
			if err := s.sync.syncOnce(ctx); err != nil {
				glog.Errorf("Override sync failed: %s", err)
			}
		case <-backstop.C:
			if err := s.sync.syncOnce(ctx); err != nil {
				glog.Errorf("Override backstop sync failed: %s", err)
			}
		}
	}
}

// wake marks a sync as due without blocking the notification reader.
func (s *Store) wake() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// listen keeps a dedicated connection waiting on the notify channel, reconnecting
// with backoff.
//
// LISTEN is issued and committed before any read happens, per the PostgreSQL
// documentation's ordering rule: listen, then inspect, then rely on
// notifications. The reverse order leaves a window where a change is in neither.
// Because notifications are lost while disconnected, every successful reconnect
// also wakes a sync rather than assuming nothing happened.
func (s *Store) listen(ctx context.Context) {
	attempt := 0
	for ctx.Err() == nil {
		started := time.Now()
		err := s.listenOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		attempt = nextAttempt(attempt, time.Since(started), s.opts.MaxBackoff)
		delay := backoff(attempt, s.opts.MaxBackoff)
		glog.Errorf("Notification listener dropped (retrying in %s): %s", delay, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// listenOnce holds one listening session until it fails.
func (s *Store) listenOnce(ctx context.Context) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquiring listener connection: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "LISTEN "+NotifyChannel); err != nil {
		return fmt.Errorf("issuing LISTEN: %w", err)
	}

	// A reconnect may have missed notifications, and a first connect must not
	// assume the snapshot is current.
	s.wake()

	// Each wait is bounded so a permanently quiet channel still produces traffic.
	// Without it the socket carries no bytes at all between notifications, and a
	// middlebox with an inactivity timeout closes it — which is exactly what the
	// HAProxy fronting Patroni does at 30 minutes.
	for {
		waitCtx, cancelWait := context.WithTimeout(ctx, s.opts.ListenPing)
		_, err := conn.Conn().WaitForNotification(waitCtx)
		// Cancelled explicitly rather than deferred: a defer inside this loop
		// would leak one timer per ping for the life of the session.
		cancelWait()

		if err == nil {
			s.wake()
			continue
		}
		// Only the ping timer firing is recoverable. Shutdown cancels the outer
		// context, which surfaces here too, so check it before pinging or a
		// closing store would spin.
		if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return fmt.Errorf("waiting for notification: %w", err)
		}
		// A failed ping is how a genuinely dead connection gets noticed: return
		// so the caller tears the session down and builds a new one.
		if err := conn.Ping(ctx); err != nil {
			return fmt.Errorf("pinging idle listener: %w", err)
		}
	}
}

// nextAttempt returns the attempt number to size the next backoff with, given
// how long the session that just ended lasted.
//
// A session that outlived threshold is evidence the connection genuinely
// recovered, so the count restarts. Anything shorter is not: resetting on any
// non-instant return would let a connection that dies after two seconds every
// time hammer the database forever. Threshold is the longest backoff, since a
// session shorter than the delay that preceded it has proved nothing.
func nextAttempt(attempt int, session, threshold time.Duration) int {
	if session >= threshold {
		return 1
	}
	return attempt + 1
}

// backoff returns an exponential delay with jitter, capped at max.
func backoff(attempt int, max time.Duration) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := time.Second << min(attempt-1, 16)
	if d > max || d <= 0 {
		d = max
	}
	// Jitter avoids a fleet reconnecting in lockstep after a failover.
	jitter := time.Duration(rand.Int64N(int64(d/2) + 1))
	return d/2 + jitter
}

// syncer holds the cursor and decides between a delta and a full re-read.
type syncer struct {
	opts        Options
	reader      deltaReader
	index       subnetIndex
	publish     func(*Snapshot)
	cursor      int64
	purgedBelow int64
	// live records the state most recently applied, so it can be persisted.
	live         Delta
	failures     int
	fromSnapshot bool
}

// newSyncer returns a syncer over reader, publishing through publish.
func newSyncer(o Options, r deltaReader, publish func(*Snapshot)) *syncer {
	return &syncer{
		opts:    o,
		reader:  r,
		index:   newRebuildIndex(o.Family),
		publish: publish,
	}
}

// restoreFromSnapshot publishes on-disk state, reporting whether anything was
// restored. Failure is expected on a first run and is not an error.
func (sy *syncer) restoreFromSnapshot() bool {
	file, err := loadSnapshot(sy.opts.SnapshotPath, sy.opts.Family)
	if err != nil {
		if !errors.Is(err, errNoSnapshot) {
			glog.Errorf("Ignoring unusable snapshot %s: %s", sy.opts.SnapshotPath, err)
		} else {
			glog.Infof("No usable snapshot at %s, will read everything from the database",
				sy.opts.SnapshotPath)
		}
		return false
	}

	d, err := file.delta()
	if err != nil {
		glog.Errorf("Ignoring unusable snapshot %s: %s", sy.opts.SnapshotPath, err)
		return false
	}

	snap, err := sy.index.Reset(d)
	if err != nil {
		glog.Errorf("Ignoring unusable snapshot %s: %s", sy.opts.SnapshotPath, err)
		return false
	}

	sy.cursor = file.Cursor
	sy.purgedBelow = file.PurgedBelow
	sy.live = d
	sy.fromSnapshot = true
	sy.publish(snap)
	sy.opts.Metrics.observeApplied(snap, true, true)
	glog.Infof("Restored %d override rule(s) from snapshot at version %d",
		snap.Rules.Len(), file.Cursor)
	return true
}

// syncOnce brings the published snapshot up to date.
//
// The cursor is only trusted when it can be proven current. A cursor of zero, or
// one at or below the purge watermark, means deletions may have happened that no
// tombstone survives to describe — so the only safe response is to read
// everything. Additions and edits are self-correcting because the row is still
// present with a higher version; deletions are the sole lossy case, and only once
// their tombstone has been purged.
func (sy *syncer) syncOnce(ctx context.Context) error {
	if err := sy.attempt(ctx); err != nil {
		sy.failures++
		sy.opts.Metrics.observeFailure(sy.failures)
		return err
	}
	sy.failures = 0
	return nil
}

// attempt performs one sync, leaving the published snapshot untouched on failure.
func (sy *syncer) attempt(ctx context.Context) error {
	if sy.cursor <= 0 {
		return sy.reset(ctx, "no usable cursor")
	}

	started := time.Now()
	version, purgedBelow, err := sy.reader.ReadVersion(ctx)
	if err != nil {
		// Currency cannot be proven, but neither can anything be read; retrying is
		// the right response, not a full read that would fail the same way.
		return fmt.Errorf("reading change version: %w", err)
	}
	sy.opts.Metrics.observeQuery(queryKindVersion, time.Since(started))
	sy.purgedBelow = purgedBelow

	// Strict, not inclusive. The watermark is the highest version whose tombstones
	// may have been purged, so this relay is only at risk if a purged tombstone
	// sits *above* its cursor. An equal cursor has already seen everything that
	// was purged.
	//
	// Getting this wrong is expensive rather than unsafe: the retention job sets
	// the watermark to the fleet-minimum applied version, so in the steady state
	// every caught-up relay has cursor == watermark. An inclusive comparison there
	// makes every relay re-read the whole table on every tick, which is the load
	// the delta cursor exists to avoid.
	if sy.cursor < purgedBelow {
		return sy.reset(ctx,
			fmt.Sprintf("cursor %d is below the purge watermark %d, so deletions may "+
				"have happened that no surviving tombstone describes",
				sy.cursor, purgedBelow))
	}
	if version == sy.cursor {
		// Nothing has changed. Republishing would be wasted work.
		return nil
	}
	if version < sy.cursor {
		return sy.reset(ctx,
			fmt.Sprintf("database version %d is behind cursor %d, which means this is a "+
				"different database or it was reset", version, sy.cursor))
	}

	started = time.Now()
	d, err := sy.reader.ReadDelta(ctx, sy.cursor)
	if err != nil {
		return fmt.Errorf("reading delta from %d: %w", sy.cursor, err)
	}
	sy.opts.Metrics.observeQuery(queryKindDelta, time.Since(started))
	sy.opts.Metrics.observeDeltaSync()
	// Re-checked against the watermark seen in the same snapshot as the rows, in
	// case purging happened between the two reads.
	if sy.cursor < d.PurgedBelow {
		return sy.reset(ctx,
			fmt.Sprintf("cursor %d fell below the purge watermark %d mid-sync",
				sy.cursor, d.PurgedBelow))
	}

	snap, err := sy.index.Apply(d)
	if err != nil {
		return fmt.Errorf("applying delta: %w", err)
	}

	sy.mergeLive(d)
	sy.commit(snap, d, false)
	return nil
}

// reset re-reads everything and replaces the index state.
func (sy *syncer) reset(ctx context.Context, why string) error {
	glog.Infof("Reading all overrides: %s", why)

	started := time.Now()
	d, err := sy.reader.ReadAll(ctx)
	if err != nil {
		return fmt.Errorf("full read: %w", err)
	}
	sy.opts.Metrics.observeQuery(queryKindFull, time.Since(started))
	sy.opts.Metrics.observeFullRead()

	snap, err := sy.index.Reset(d)
	if err != nil {
		return fmt.Errorf("rebuilding from full read: %w", err)
	}

	sy.live = d
	sy.purgedBelow = d.PurgedBelow
	sy.commit(snap, d, true)
	return nil
}

// commit advances the cursor, publishes and persists.
func (sy *syncer) commit(snap *Snapshot, d Delta, wasReset bool) {
	sy.cursor = d.Version
	sy.fromSnapshot = false
	sy.publish(snap)
	sy.opts.Metrics.observeApplied(snap, wasReset, false)

	// Persisted after publishing: the snapshot is a convenience for the next
	// start, so a write failure must not stop the relay using state it already
	// has.
	if err := writeSnapshot(sy.opts.SnapshotPath,
		newSnapFile(sy.opts.Family, sy.cursor, sy.purgedBelow, sy.live)); err != nil {
		glog.Errorf("Failed to persist override snapshot: %s", err)
	}
}

// mergeLive folds a delta into the live state kept for persistence, dropping
// tombstoned rows so the snapshot holds live rows only.
func (sy *syncer) mergeLive(d Delta) {
	sy.live.Servers = mergeRows(sy.live.Servers, d.Servers,
		func(s Server) (int64, bool) { return s.ID, s.Deleted })
	sy.live.Tiers = mergeRows(sy.live.Tiers, d.Tiers,
		func(t Tier) (int64, bool) { return t.ID, t.Deleted })
	sy.live.Members = mergeRows(sy.live.Members, d.Members,
		func(m Member) (int64, bool) { return m.ID, m.Deleted })
	sy.live.Rules = mergeRows(sy.live.Rules, d.Rules,
		func(r Rule) (int64, bool) { return r.ID, r.Deleted })
	sy.live.Version = d.Version
	sy.live.PurgedBelow = d.PurgedBelow
}

// mergeRows applies changes to rows by id, dropping tombstoned entries and
// keeping first-seen order so a persisted snapshot is stable across syncs.
func mergeRows[T any](rows, changes []T, key func(T) (int64, bool)) []T {
	if len(changes) == 0 {
		return rows
	}

	order := make([]int64, 0, len(rows)+len(changes))
	vals := make(map[int64]T, len(rows)+len(changes))
	// Position is tracked separately from presence, so an id deleted and re-added
	// within one batch keeps its single slot in the ordering rather than being
	// appended twice.
	placed := make(map[int64]bool, len(rows)+len(changes))

	remember := func(id int64, v T) {
		if !placed[id] {
			placed[id] = true
			order = append(order, id)
		}
		vals[id] = v
	}

	for _, r := range rows {
		id, _ := key(r)
		remember(id, r)
	}
	for _, c := range changes {
		id, deleted := key(c)
		if deleted {
			delete(vals, id)
			continue
		}
		remember(id, c)
	}

	out := make([]T, 0, len(vals))
	for _, id := range order {
		if v, ok := vals[id]; ok {
			out = append(out, v)
		}
	}
	return out
}
