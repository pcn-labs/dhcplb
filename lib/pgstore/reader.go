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
	"math"
	"net"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
)

// reader fetches change batches from PostgreSQL.
//
// Every read happens inside one REPEATABLE READ READ ONLY transaction so that
// rules and the tier membership they resolve through come from a single MVCC
// snapshot. A batch can therefore never be half-applied, which matters because a
// rule's usability depends on rows in another table.
type reader struct {
	db       queryer
	family   int
	pageSize int
}

// queryer is the subset of a pgx pool the reader needs, so tests can substitute
// something cheaper than a live pool.
type queryer interface {
	BeginTx(ctx context.Context, txOptions pgx.TxOptions) (pgx.Tx, error)
}

// defaultPageSize bounds how many rows one query returns. It exists for the bulk
// case: any operation that touches every row makes "version > cursor" return the
// whole table, which is exactly the full read this design avoids. Paging keeps
// memory bounded while still publishing the batch once.
const defaultPageSize = 5000

// newReader returns a reader over db for one address family.
func newReader(db queryer, family, pageSize int) *reader {
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	return &reader{db: db, family: family, pageSize: pageSize}
}

// ReadDelta returns every change with a version above cursor, including
// tombstones so that deletions propagate.
func (r *reader) ReadDelta(ctx context.Context, cursor int64) (Delta, error) {
	return r.read(ctx, cursor, false)
}

// ReadAll returns the complete live state, excluding tombstones. It is used for a
// cold start and whenever the cursor can no longer be trusted.
func (r *reader) ReadAll(ctx context.Context) (Delta, error) {
	return r.read(ctx, 0, true)
}

// ReadVersion returns the current change version and purge watermark. It is the
// cheap check that lets the periodic backstop do nothing when nothing has changed.
func (r *reader) ReadVersion(ctx context.Context) (version, purgedBelow int64, err error) {
	tx, err := r.begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	version, purgedBelow, err = readVersionTx(ctx, tx)
	if err != nil {
		return 0, 0, err
	}
	return version, purgedBelow, nil
}

// ReadSchemaVersion returns the schema revision recorded in the database. It is a
// plain SELECT: the relay never writes this value and never applies DDL.
func (r *reader) ReadSchemaVersion(ctx context.Context) (int, error) {
	tx, err := r.begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var version int
	err = tx.QueryRow(ctx,
		`SELECT version FROM dhcplb_schema_version WHERE id = 1`).Scan(&version)
	if err != nil {
		return 0, fmt.Errorf("reading schema version: %w", err)
	}
	return version, nil
}

// begin opens the read-only repeatable-read transaction all reads share.
func (r *reader) begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("beginning read transaction: %w", err)
	}
	return tx, nil
}

// read fetches one batch. The version counter is read first, inside the same
// snapshot, and becomes the batch's cursor: anything committed before the
// snapshot is visible, so no committed change below that version can be missed.
func (r *reader) read(ctx context.Context, cursor int64, liveOnly bool) (Delta, error) {
	tx, err := r.begin(ctx)
	if err != nil {
		return Delta{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	version, purgedBelow, err := readVersionTx(ctx, tx)
	if err != nil {
		return Delta{}, err
	}

	d := Delta{Version: version, PurgedBelow: purgedBelow}
	p := pager{tx: tx, family: r.family, cursor: cursor, pageSize: r.pageSize, liveOnly: liveOnly}

	if err := p.run(ctx, serverQuery, func(rows pgx.Rows) (int64, int64, error) {
		s, err := scanServer(rows)
		if err != nil {
			return 0, 0, err
		}
		d.Servers = append(d.Servers, s.Server)
		return s.version, s.ID, nil
	}); err != nil {
		return Delta{}, fmt.Errorf("reading servers: %w", err)
	}

	if err := p.run(ctx, tierQuery, func(rows pgx.Rows) (int64, int64, error) {
		t, err := scanTier(rows)
		if err != nil {
			return 0, 0, err
		}
		d.Tiers = append(d.Tiers, t.Tier)
		return t.version, t.ID, nil
	}); err != nil {
		return Delta{}, fmt.Errorf("reading tiers: %w", err)
	}

	if err := p.run(ctx, memberQuery, func(rows pgx.Rows) (int64, int64, error) {
		m, err := scanMember(rows)
		if err != nil {
			return 0, 0, err
		}
		d.Members = append(d.Members, m.Member)
		return m.version, m.ID, nil
	}); err != nil {
		return Delta{}, fmt.Errorf("reading tier members: %w", err)
	}

	if err := p.run(ctx, ruleQuery, func(rows pgx.Rows) (int64, int64, error) {
		rule, err := scanRule(rows)
		if err != nil {
			return 0, 0, err
		}
		d.Rules = append(d.Rules, rule.Rule)
		return rule.version, rule.ID, nil
	}); err != nil {
		return Delta{}, fmt.Errorf("reading subnet overrides: %w", err)
	}

	return d, nil
}

// readVersionTx reads the change counter and purge watermark.
func readVersionTx(ctx context.Context, tx pgx.Tx) (version, purgedBelow int64, err error) {
	err = tx.QueryRow(ctx,
		`SELECT version, purged_below_version FROM dhcplb_config_version WHERE id = 1`,
	).Scan(&version, &purgedBelow)
	if err != nil {
		return 0, 0, fmt.Errorf("reading change version: %w", err)
	}
	return version, purgedBelow, nil
}

// pager walks a table in (version, id) order, a page at a time.
type pager struct {
	tx       pgx.Tx
	family   int
	cursor   int64
	pageSize int
	liveOnly bool
}

// run executes the paged query, calling scan for each row. scan returns the row's
// version and id so the next page can resume immediately after it — keyset paging
// rather than OFFSET, so page cost does not grow with depth.
func (p pager) run(
	ctx context.Context, tmpl string, scan func(pgx.Rows) (int64, int64, error),
) error {
	lastVersion, lastID := p.cursor, int64(math.MinInt64)

	deleted := ""
	if p.liveOnly {
		deleted = " AND deleted_at IS NULL"
	}
	query := fmt.Sprintf(tmpl, deleted)

	for {
		rows, err := p.tx.Query(ctx, query,
			p.family, p.cursor, lastVersion, lastID, p.pageSize)
		if err != nil {
			return err
		}

		count := 0
		for rows.Next() {
			v, id, err := scan(rows)
			if err != nil {
				rows.Close()
				return err
			}
			lastVersion, lastID = v, id
			count++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// A short page means the table is exhausted for this snapshot.
		if count < p.pageSize {
			return nil
		}
	}
}

// The %s is replaced with a tombstone filter for full reads. Placeholders are
// $1 family, $2 cursor, $3 last version, $4 last id, $5 page size. The keyset
// predicate resumes strictly after the previous page's final row.
const keysetTail = `%s
	  AND version > $2
	  AND (version > $3 OR (version = $3 AND id > $4))
	ORDER BY version, id
	LIMIT $5`

const serverQuery = `
	SELECT id, host, port, family, pool, version, deleted_at IS NOT NULL
	  FROM dhcplb_server
	 WHERE family = $1` + keysetTail

const tierQuery = `
	SELECT id, name, family, mode, all_down, version, deleted_at IS NOT NULL
	  FROM dhcplb_tier
	 WHERE family = $1` + keysetTail

const memberQuery = `
	SELECT id, tier_id, server_id, version, deleted_at IS NOT NULL
	  FROM dhcplb_tier_member
	 WHERE family = $1` + keysetTail

const ruleQuery = `
	SELECT id, prefix, host, tier_id, expires_at, version, deleted_at IS NOT NULL
	  FROM dhcplb_subnet_override
	 WHERE family = $1` + keysetTail

// versioned pairs a row with the version it was stamped with.
type versionedServer struct {
	Server
	version int64
}

type versionedTier struct {
	Tier
	version int64
}

type versionedMember struct {
	Member
	version int64
}

type versionedRule struct {
	Rule
	version int64
}

func scanServer(rows pgx.Rows) (versionedServer, error) {
	var (
		out  versionedServer
		port *int32
		pool *string
	)
	if err := rows.Scan(&out.ID, &out.Host, &port, &out.Family,
		&pool, &out.version, &out.Deleted); err != nil {
		return versionedServer{}, err
	}
	if port != nil {
		out.Port = int(*port)
	}
	if pool != nil {
		out.Pool = *pool
	}
	return out, nil
}

func scanTier(rows pgx.Rows) (versionedTier, error) {
	var out versionedTier
	if err := rows.Scan(&out.ID, &out.Name, &out.Family, &out.Mode, &out.AllDown,
		&out.version, &out.Deleted); err != nil {
		return versionedTier{}, err
	}
	return out, nil
}

func scanMember(rows pgx.Rows) (versionedMember, error) {
	var out versionedMember
	if err := rows.Scan(&out.ID, &out.TierID, &out.ServerID,
		&out.version, &out.Deleted); err != nil {
		return versionedMember{}, err
	}
	return out, nil
}

func scanRule(rows pgx.Rows) (versionedRule, error) {
	var (
		out     versionedRule
		prefix  netip.Prefix
		host    *netip.Addr
		tierID  *int64
		expires *time.Time
	)
	if err := rows.Scan(&out.ID, &prefix, &host, &tierID, &expires,
		&out.version, &out.Deleted); err != nil {
		return versionedRule{}, err
	}

	out.Prefix = &net.IPNet{
		IP:   prefix.Masked().Addr().AsSlice(),
		Mask: net.CIDRMask(prefix.Bits(), prefix.Addr().BitLen()),
	}
	if host != nil {
		out.Host = host.String()
	}
	if tierID != nil {
		out.TierID = *tierID
	}
	if expires != nil {
		out.ExpiresAt = *expires
		out.HasExpiry = true
	}
	return out, nil
}
