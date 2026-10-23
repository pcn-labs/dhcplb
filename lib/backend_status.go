/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
)

// TierLister is implemented by sourcers that can enumerate every tier. The
// backend status uses it to see tiers no rule happens to be routing to; a
// sourcer without it contributes only its stable and RC pools.
type TierLister interface {
	ListTiers() (map[string]TierInfo, error)
}

// GroupStatus is one pool or tier: how many backends it holds and how many of
// them the health intake has marked down.
type GroupStatus struct {
	Kind    string `json:"kind"` // "pool" or "tier"
	Name    string `json:"name"`
	Members int    `json:"members"`
	Down    int    `json:"down"`
}

// BackendStatus is the relay's view of whether it has anywhere left to send
// DHCP. Members and Down count DISTINCT backends (address:port) across every
// group, so a backend in a pool and a tier is one member.
//
// AllDown is true only when there is at least one member and every member is
// marked down. A backend the health platform never reported on is up, so an
// unchecked member always keeps AllDown false, and a relay with no members at
// all is not all down -- that is configuration, not a health verdict.
type BackendStatus struct {
	Family  int           `json:"family"`
	Groups  []GroupStatus `json:"groups"`
	Members int           `json:"members"`
	Down    int           `json:"down"`
	AllDown bool          `json:"all_down"`
}

// ComputeBackendStatus reads the stable pool, the RC pool and, when src is a
// TierLister, every tier (fan-out ones included), and judges them against
// backends. Groups come pools first, then tiers sorted by name. Any sourcer
// error is returned: a status built from part of the membership could report
// all-down while a member it never saw is up.
func ComputeBackendStatus(family int, src DHCPServerSourcer, backends *BackendState) (BackendStatus, error) {
	stable, err := src.GetStableServers()
	if err != nil {
		return BackendStatus{}, fmt.Errorf("stable pool: %w", err)
	}
	rc, err := src.GetRCServers()
	if err != nil {
		return BackendStatus{}, fmt.Errorf("RC pool: %w", err)
	}
	st := BackendStatus{Family: family, Groups: []GroupStatus{}}
	seen := make(map[serverKey]bool)
	add := func(kind, name string, list []*DHCPServer) {
		g := GroupStatus{Kind: kind, Name: name, Members: len(list)}
		for _, s := range list {
			up := backends.Up(s)
			if !up {
				g.Down++
			}
			k := keyOf(s)
			if _, dup := seen[k]; !dup {
				seen[k] = up
			}
		}
		st.Groups = append(st.Groups, g)
	}
	add("pool", "stable", stable)
	add("pool", "rc", rc)
	if tl, ok := src.(TierLister); ok {
		tiers, err := tl.ListTiers()
		if err != nil {
			return BackendStatus{}, fmt.Errorf("tiers: %w", err)
		}
		names := make([]string, 0, len(tiers))
		for name := range tiers {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			add("tier", name, tiers[name].Servers)
		}
	}
	st.Members = len(seen)
	for _, up := range seen {
		if !up {
			st.Down++
		}
	}
	st.AllDown = st.Members > 0 && st.Down == st.Members
	return st, nil
}

// errNoConfig is the status before the first config has been loaded.
var errNoConfig = errors.New("no config loaded yet")

// StatusView computes the backend status against whichever Config is current.
// The health API starts before the first config loads, so the view is built
// empty and Set on the initial load and on every reload.
type StatusView struct {
	family   int
	backends *BackendState
	config   atomic.Pointer[Config]
}

// NewStatusView returns a view with no config yet.
func NewStatusView(family int, backends *BackendState) *StatusView {
	return &StatusView{family: family, backends: backends}
}

// Set makes c the config the status is computed from.
func (v *StatusView) Set(c *Config) {
	v.config.Store(c)
}

// Status computes the current backend status, or errors before the first Set.
func (v *StatusView) Status() (BackendStatus, error) {
	c := v.config.Load()
	if c == nil {
		return BackendStatus{}, errNoConfig
	}
	return ComputeBackendStatus(v.family, c.HostSourcer, v.backends)
}
