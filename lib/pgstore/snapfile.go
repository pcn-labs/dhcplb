/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"time"
)

// snapFormatVersion is the on-disk layout version. A snapshot written by a
// different version is treated as absent rather than guessed at.
const snapFormatVersion = 2

// errNoSnapshot reports that no usable snapshot exists on disk. Callers treat it
// the same as a corrupt one: escalate to a full read.
var errNoSnapshot = errors.New("no usable snapshot")

// snapFile is the persisted form of everything needed to resume serving without
// the database: the row state, and the cursor it corresponds to.
//
// It exists so that a relay restarting during a database outage comes back with
// the rules it had, rather than with none. Because servers and tiers (with
// their mode) are stored too, that includes the backend inventory — without
// which the relay would have nothing to route to at all.
type snapFile struct {
	FormatVersion int        `json:"format_version"`
	WrittenAt     time.Time  `json:"written_at"`
	Cursor        int64      `json:"cursor"`
	PurgedBelow   int64      `json:"purged_below_version"`
	Family        int        `json:"family"`
	Servers       []Server   `json:"servers"`
	Tiers         []Tier     `json:"tiers"`
	Members       []Member   `json:"members"`
	Rules         []ruleJSON `json:"rules"`
}

// ruleJSON is Rule with a JSON-friendly prefix. net.IPNet does not round-trip
// through encoding/json, so the prefix is stored in CIDR notation.
type ruleJSON struct {
	ID        int64     `json:"id"`
	Prefix    string    `json:"prefix"`
	Host      string    `json:"host,omitempty"`
	TierID    int64     `json:"tier_id,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	HasExpiry bool      `json:"has_expiry,omitempty"`
}

// delta renders the snapshot as a Delta suitable for subnetIndex.Reset.
// Tombstones are never persisted — the file holds live state only — so every row
// here is an assertion that it exists.
func (s snapFile) delta() (Delta, error) {
	d := Delta{
		Servers:     s.Servers,
		Tiers:       s.Tiers,
		Members:     s.Members,
		Version:     s.Cursor,
		PurgedBelow: s.PurgedBelow,
	}
	for _, r := range s.Rules {
		prefix, err := parseCIDR(r.Prefix)
		if err != nil {
			return Delta{}, fmt.Errorf("snapshot rule %d: %w", r.ID, err)
		}
		d.Rules = append(d.Rules, Rule{
			ID:        r.ID,
			Prefix:    prefix,
			Host:      r.Host,
			TierID:    r.TierID,
			ExpiresAt: r.ExpiresAt,
			HasExpiry: r.HasExpiry,
		})
	}
	return d, nil
}

// newSnapFile captures live state for persistence.
func newSnapFile(family int, cursor, purgedBelow int64, d Delta) snapFile {
	s := snapFile{
		FormatVersion: snapFormatVersion,
		WrittenAt:     time.Now().UTC(),
		Cursor:        cursor,
		PurgedBelow:   purgedBelow,
		Family:        family,
		Servers:       d.Servers,
		Tiers:         d.Tiers,
		Members:       d.Members,
	}
	for _, r := range d.Rules {
		if r.Prefix == nil {
			continue
		}
		s.Rules = append(s.Rules, ruleJSON{
			ID:        r.ID,
			Prefix:    r.Prefix.String(),
			Host:      r.Host,
			TierID:    r.TierID,
			ExpiresAt: r.ExpiresAt,
			HasExpiry: r.HasExpiry,
		})
	}
	return s
}

// writeSnapshot persists the snapshot atomically: a temporary file in the same
// directory, then a rename. A crash mid-write therefore leaves either the old
// snapshot or the new one, never a truncated file that would read as corrupt.
func writeSnapshot(path string, s snapFile) error {
	if path == "" {
		return errors.New("snapshot path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("creating snapshot directory: %w", err)
	}

	body, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encoding snapshot: %w", err)
	}

	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp*")
	if err != nil {
		return fmt.Errorf("creating temporary snapshot: %w", err)
	}
	tmpName := tmp.Name()
	// Best-effort cleanup if anything below fails; a successful rename makes this
	// a no-op.
	defer func() { _ = os.Remove(tmpName) }()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("setting snapshot permissions: %w", err)
	}
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing snapshot: %w", err)
	}
	// Durability before the rename, so the rename cannot expose an empty file
	// after a power loss.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("syncing snapshot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing snapshot: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("installing snapshot: %w", err)
	}
	return nil
}

// loadSnapshot reads a snapshot. A missing, unreadable, malformed or
// wrong-version file all return errNoSnapshot, because the caller's response to
// each is identical: do not trust the cursor, read everything.
func loadSnapshot(path string, family int) (snapFile, error) {
	if path == "" {
		return snapFile{}, errNoSnapshot
	}
	body, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return snapFile{}, errNoSnapshot
		}
		return snapFile{}, fmt.Errorf("reading snapshot: %w", err)
	}

	var s snapFile
	if err := json.Unmarshal(body, &s); err != nil {
		return snapFile{}, fmt.Errorf("%w: malformed snapshot: %v", errNoSnapshot, err)
	}
	if s.FormatVersion != snapFormatVersion {
		return snapFile{}, fmt.Errorf(
			"%w: snapshot format %d, want %d", errNoSnapshot, s.FormatVersion, snapFormatVersion)
	}
	if s.Family != family {
		return snapFile{}, fmt.Errorf(
			"%w: snapshot is for family %d, want %d", errNoSnapshot, s.Family, family)
	}
	if s.Cursor <= 0 {
		// A zero cursor cannot be caught up from, so it is no better than absent.
		return snapFile{}, fmt.Errorf("%w: snapshot has no usable cursor", errNoSnapshot)
	}
	return s, nil
}

// parseCIDR parses a prefix in CIDR notation, rejecting host bits the way the
// database's cidr type does.
func parseCIDR(s string) (*net.IPNet, error) {
	ip, network, err := net.ParseCIDR(s)
	if err != nil {
		return nil, fmt.Errorf("invalid prefix %q: %w", s, err)
	}
	if !ip.Equal(network.IP) {
		return nil, fmt.Errorf("prefix %q has bits set to the right of the mask", s)
	}
	return network, nil
}
