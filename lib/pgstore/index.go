/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"fmt"
	"slices"

	"github.com/golang/glog"
	dhcplb "github.com/meta/dhcplb/lib"
	"github.com/meta/dhcplb/lib/lpm"
)

// subnetIndex turns a batch of changes into the next snapshot to publish.
//
// The interface is delta-shaped deliberately. A snapshot-shaped seam — "here is
// the whole rule set, hand back a trie" — would foreclose an incremental
// implementation, because incremental updates must know what changed. rebuildIndex
// is the only implementation today; a copy-on-write variant that patches the trie
// in place instead of rebuilding it can be dropped in behind this interface if the
// rebuild cost ever justifies it.
type subnetIndex interface {
	// Apply merges changes into the current state and returns the new snapshot.
	Apply(d Delta) (*Snapshot, error)
	// Reset discards all current state and rebuilds from d alone. It must replace
	// rather than merge: anything absent from d is gone.
	Reset(d Delta) (*Snapshot, error)
}

// rebuildIndex keeps the authoritative row state in maps and builds a fresh trie
// on every batch. The maps live here rather than in the store so that swapping in
// a copy-on-write implementation does not leave redundant state behind.
type rebuildIndex struct {
	family  int
	servers map[int64]Server
	tiers   map[int64]Tier
	members map[int64]Member
	rules   map[int64]Rule
}

// newRebuildIndex returns an empty index for one address family.
func newRebuildIndex(family int) *rebuildIndex {
	return &rebuildIndex{
		family:  family,
		servers: make(map[int64]Server),
		tiers:   make(map[int64]Tier),
		members: make(map[int64]Member),
		rules:   make(map[int64]Rule),
	}
}

// Apply merges the delta into the held state and rebuilds the snapshot.
func (ix *rebuildIndex) Apply(d Delta) (*Snapshot, error) {
	ix.merge(d)
	return ix.build(d.Version)
}

// Reset clears all state before merging, so rows deleted while this relay was
// disconnected — and whose tombstones may since have been purged — cannot
// survive. Merging here instead of replacing is the bug this method exists to
// avoid.
func (ix *rebuildIndex) Reset(d Delta) (*Snapshot, error) {
	ix.servers = make(map[int64]Server, len(d.Servers))
	ix.tiers = make(map[int64]Tier, len(d.Tiers))
	ix.members = make(map[int64]Member, len(d.Members))
	ix.rules = make(map[int64]Rule, len(d.Rules))
	ix.merge(d)
	return ix.build(d.Version)
}

// merge folds a delta into the held maps, dropping tombstoned rows.
func (ix *rebuildIndex) merge(d Delta) {
	for _, s := range d.Servers {
		if s.Deleted {
			delete(ix.servers, s.ID)
			continue
		}
		ix.servers[s.ID] = s
	}
	for _, t := range d.Tiers {
		if t.Deleted {
			delete(ix.tiers, t.ID)
			continue
		}
		ix.tiers[t.ID] = t
	}
	for _, m := range d.Members {
		if m.Deleted {
			delete(ix.members, m.ID)
			continue
		}
		ix.members[m.ID] = m
	}
	for _, r := range d.Rules {
		if r.Deleted {
			delete(ix.rules, r.ID)
			continue
		}
		ix.rules[r.ID] = r
	}
}

// build materialises pools, tier membership and the override trie from the held
// state.
//
// Rules are re-evaluated in full on every build, which is what makes the
// cross-table dependency correct: removing a tier's last member changes whether
// the rules pointing at that tier are loadable, even though no rule row changed.
func (ix *rebuildIndex) build(version int64) (*Snapshot, error) {
	trie, err := lpm.New[dhcplb.SubnetOverride](trieWidth(ix.family))
	if err != nil {
		return nil, fmt.Errorf("creating trie: %w", err)
	}

	snap := &Snapshot{
		Rules:   trie,
		Tiers:   make(map[string]dhcplb.TierInfo),
		Version: version,
	}

	// Resolve the inventory once; a row that cannot be turned into a reachable
	// server is dropped and counted rather than failing the whole batch.
	resolved := make(map[int64]*dhcplb.DHCPServer, len(ix.servers))
	for id, s := range ix.servers {
		if s.Family != ix.family {
			continue
		}
		srv, err := s.DHCPServer()
		if err != nil {
			glog.Errorf("Dropping unusable server row: %s", err)
			snap.Rejected++
			continue
		}
		resolved[id] = srv
		switch s.Pool {
		case PoolStable:
			snap.Stable = append(snap.Stable, srv)
		case PoolRC:
			snap.RC = append(snap.RC, srv)
		}
	}

	// Tier membership, keyed by name for GetServersFromTier.
	byTierID := make(map[int64][]*dhcplb.DHCPServer, len(ix.tiers))
	for _, m := range ix.members {
		tier, ok := ix.tiers[m.TierID]
		if !ok || tier.Family != ix.family {
			continue
		}
		srv, ok := resolved[m.ServerID]
		if !ok {
			continue
		}
		byTierID[m.TierID] = append(byTierID[m.TierID], srv)
	}
	for id, tier := range ix.tiers {
		if tier.Family != ix.family {
			continue
		}
		if members := byTierID[id]; len(members) > 0 {
			snap.Tiers[tier.Name] = dhcplb.TierInfo{
				Servers: members,
				FanOut:  tier.Mode == TierModeFanOut && ix.family == 4,
				AllDown: dhcplb.AllDownPolicy(tier.AllDown),
			}
		}
	}

	// Sorted by id so a build is deterministic. Map iteration order would
	// otherwise decide which of two rules sharing a prefix wins — the database
	// forbids that, but a deterministic build is easier to test and to reason
	// about when it does not.
	ids := make([]int64, 0, len(ix.rules))
	for id := range ix.rules {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	for _, id := range ids {
		if err := ix.insertRule(trie, byTierID, ix.rules[id]); err != nil {
			glog.Errorf("Dropping unusable override rule: %s", err)
			snap.Rejected++
		}
	}

	return snap, nil
}

// insertRule adds one rule to the trie, resolving its tier and refusing rules
// that cannot route anywhere useful.
func (ix *rebuildIndex) insertRule(
	trie *lpm.Trie[dhcplb.SubnetOverride],
	byTierID map[int64][]*dhcplb.DHCPServer,
	r Rule,
) error {
	if r.Prefix == nil {
		return fmt.Errorf("rule %d has no prefix", r.ID)
	}

	tierName := ""
	// Host takes precedence over tier, matching the file-based semantics, so a
	// rule with a host needs no tier resolution at all.
	if r.Host == "" {
		tier, ok := ix.tiers[r.TierID]
		if !ok {
			return fmt.Errorf("rule %d for %s references unknown tier %d",
				r.ID, r.Prefix, r.TierID)
		}
		if tier.Family != ix.family {
			return fmt.Errorf("rule %d for %s references tier %q of family %d",
				r.ID, r.Prefix, tier.Name, tier.Family)
		}
		// An empty tier would make the request path drop the packet outright.
		// Leaving the rule out instead lets traffic fall through to normal load
		// balancing, which is the less surprising failure.
		if len(byTierID[r.TierID]) == 0 {
			return fmt.Errorf("rule %d for %s targets tier %q which has no live members",
				r.ID, r.Prefix, tier.Name)
		}
		tierName = tier.Name
	}

	value := dhcplb.SubnetOverride{
		Network:  r.Prefix,
		Override: r.override(tierName),
	}
	if err := trie.Insert(r.Prefix, value); err != nil {
		return fmt.Errorf("rule %d for %s: %w", r.ID, r.Prefix, err)
	}
	return nil
}

// trieWidth returns the prefix key width in bits for an address family.
func trieWidth(family int) uint8 {
	if family == 6 {
		return 128
	}
	return 32
}
