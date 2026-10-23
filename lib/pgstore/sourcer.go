/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"fmt"
	"net"

	dhcplb "github.com/meta/dhcplb/lib"
)

// snapshotFunc returns the currently published snapshot. Both the sourcer and the
// override view read through one of these rather than holding a snapshot, so a
// republish is picked up without either being rebuilt.
type snapshotFunc func() *Snapshot

// sourcer serves the relay's server lookups from the published snapshot.
type sourcer struct {
	current snapshotFunc
}

// newSourcer returns a DHCPServerSourcer backed by a published snapshot.
func newSourcer(current snapshotFunc) *sourcer {
	return &sourcer{current: current}
}

// GetStableServers returns the general load-balancing pool.
func (s *sourcer) GetStableServers() ([]*dhcplb.DHCPServer, error) {
	snap := s.current()
	if snap == nil {
		return nil, fmt.Errorf("no override snapshot loaded yet")
	}
	return snap.Stable, nil
}

// GetRCServers returns the release-candidate pool used for A/B testing.
func (s *sourcer) GetRCServers() ([]*dhcplb.DHCPServer, error) {
	snap := s.current()
	if snap == nil {
		return nil, fmt.Errorf("no override snapshot loaded yet")
	}
	return snap.RC, nil
}

// GetServersFromTier returns the live members of a named tier.
//
// An unknown or empty tier is an error rather than an empty list, because the
// request path treats an error as "drop" and an empty list as a bug. Rules
// pointing at an empty tier are not loaded in the first place, so reaching here
// with one means the snapshot changed between the lookup and this call.
func (s *sourcer) GetServersFromTier(tier string) ([]*dhcplb.DHCPServer, error) {
	snap := s.current()
	if snap == nil {
		return nil, fmt.Errorf("no override snapshot loaded yet")
	}
	info, err := tierInfo(snap, tier)
	if err != nil {
		return nil, err
	}
	return info.Servers, nil
}

// GetTier returns a tier's live members and mode from one snapshot, so the two
// cannot disagree across a rebuild. Errors match GetServersFromTier.
func (s *sourcer) GetTier(tier string) (dhcplb.TierInfo, error) {
	snap := s.current()
	if snap == nil {
		return dhcplb.TierInfo{}, fmt.Errorf("no override snapshot loaded yet")
	}
	return tierInfo(snap, tier)
}

// ListTiers returns every live tier in the published snapshot, empty ones
// included, so the backend status can see the whole membership. Implements
// dhcplb.TierLister.
func (s *sourcer) ListTiers() (map[string]dhcplb.TierInfo, error) {
	snap := s.current()
	if snap == nil {
		return nil, fmt.Errorf("no override snapshot loaded yet")
	}
	return snap.Tiers, nil
}

func tierInfo(snap *Snapshot, tier string) (dhcplb.TierInfo, error) {
	info, ok := snap.Tiers[tier]
	if !ok {
		return dhcplb.TierInfo{}, fmt.Errorf("tier %q not found", tier)
	}
	if len(info.Servers) == 0 {
		return dhcplb.TierInfo{}, fmt.Errorf("tier %q has no live members", tier)
	}
	return info, nil
}

// overrideView is the request path's read handle on the subnet override table.
// It resolves the current snapshot per lookup, so a republish takes effect
// without the Config being rebuilt.
type overrideView struct {
	current snapshotFunc
}

// MatchAll forwards to the published trie, reporting no match before the first
// snapshot exists.
func (v *overrideView) MatchAll(
	ip net.IP, accept func(dhcplb.SubnetOverride) bool,
) (dhcplb.SubnetOverride, bool) {
	snap := v.current()
	if snap == nil || snap.Rules == nil {
		var zero dhcplb.SubnetOverride
		return zero, false
	}
	return snap.Rules.MatchAll(ip, accept)
}

// Lookup forwards an exact-prefix lookup to the published trie, reporting no
// match before the first snapshot exists.
func (v *overrideView) Lookup(
	network *net.IPNet, accept func(dhcplb.SubnetOverride) bool,
) (dhcplb.SubnetOverride, bool) {
	snap := v.current()
	if snap == nil || snap.Rules == nil {
		var zero dhcplb.SubnetOverride
		return zero, false
	}
	return snap.Rules.Lookup(network, accept)
}

// Len reports the number of live rules, and zero before the first snapshot.
func (v *overrideView) Len() int {
	snap := v.current()
	if snap == nil || snap.Rules == nil {
		return 0
	}
	return snap.Rules.Len()
}
