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
	"time"

	dhcplb "github.com/meta/dhcplb/lib"
)

// Pool names for a server's membership of the general load-balancing rotation.
// A server with neither is reachable only through a tier.
const (
	PoolStable = "stable"
	PoolRC     = "rc"
)

// Tier modes. A balance tier sends each packet to one member; a fan-out tier
// sends it to every member (v4 only, enforced by the schema).
const (
	TierModeBalance = "balance"
	TierModeFanOut  = "fanout"
)

// expirationLayout matches the format the request path parses override
// expirations with, so a timestamp read from the database can be handed to the
// existing per-request expiry check unchanged.
const expirationLayout = "2006/01/02 15:04 -0700"

// Server is one row of the backend server inventory.
type Server struct {
	ID      int64
	Host    string
	Port    int // 0 means "use the address family default"
	Family  int
	Pool    string // PoolStable, PoolRC, or "" for tier-only
	Deleted bool
}

// Tier is a named group of servers that a subnet override can target.
type Tier struct {
	ID      int64
	Name    string
	Family  int
	Mode    string // TierModeBalance or TierModeFanOut
	AllDown string // open (or empty), closed or fallthrough
	Deleted bool
}

// Member records that a server belongs to a tier.
type Member struct {
	ID       int64
	TierID   int64
	ServerID int64
	Deleted  bool
}

// Rule is one subnet override: a prefix plus where traffic from behind it goes.
// Host wins over TierID when both are set, matching the file-based behaviour.
type Rule struct {
	ID        int64
	Prefix    *net.IPNet
	Host      string
	TierID    int64
	ExpiresAt time.Time
	HasExpiry bool
	Deleted   bool
}

// Delta is a batch of changes read from a single MVCC snapshot, along with the
// version it brings the reader up to and the purge watermark observed at the same
// instant.
type Delta struct {
	Servers     []Server
	Tiers       []Tier
	Members     []Member
	Rules       []Rule
	Version     int64
	PurgedBelow int64
}

// Empty reports whether the delta carries no row changes at all.
func (d Delta) Empty() bool {
	return len(d.Servers) == 0 && len(d.Tiers) == 0 &&
		len(d.Members) == 0 && len(d.Rules) == 0
}

// Snapshot is the atomically published view of the database, read by both the
// request path (through Rules) and the server sourcer.
type Snapshot struct {
	// Rules answers longest-prefix lookups for the request path.
	Rules dhcplb.SubnetOverrideSource
	// Stable and RC are the general load-balancing pools.
	Stable []*dhcplb.DHCPServer
	RC     []*dhcplb.DHCPServer
	// Tiers maps a tier name to its live members and mode.
	Tiers map[string]dhcplb.TierInfo
	// Version is the change version this snapshot was built from.
	Version int64
	// Rejected counts rows that could not be loaded, for reporting.
	Rejected int
}

// defaultPort returns the DHCP port for an address family.
func defaultPort(family int) int {
	if family == 6 {
		return 547
	}
	return 67
}

// DHCPServer converts an inventory row into the relay's server representation.
// A host that is neither an IP literal nor resolvable is an error, so a bad row
// is rejected at sync time rather than producing a server the relay cannot reach.
func (s Server) DHCPServer() (*dhcplb.DHCPServer, error) {
	if s.Family != 4 && s.Family != 6 {
		return nil, fmt.Errorf("server %d: unsupported family %d", s.ID, s.Family)
	}

	port := s.Port
	if port == 0 {
		port = defaultPort(s.Family)
	}

	addr := net.ParseIP(s.Host)
	if addr == nil {
		resolved, err := resolveHost(s.Host, s.Family)
		if err != nil {
			return nil, fmt.Errorf("server %d (%q): %w", s.ID, s.Host, err)
		}
		addr = resolved
	} else if !matchesFamily(addr, s.Family) {
		return nil, fmt.Errorf("server %d: host %q is not an IPv%d address",
			s.ID, s.Host, s.Family)
	}

	return dhcplb.NewDHCPServer(s.Host, addr, port), nil
}

// matchesFamily reports whether addr belongs to the given address family.
func matchesFamily(addr net.IP, family int) bool {
	if family == 4 {
		return addr.To4() != nil
	}
	return addr.To4() == nil && addr.To16() != nil
}

// resolveHost looks up a hostname and returns the first address of the wanted
// family.
func resolveHost(host string, family int) (net.IP, error) {
	addrs, err := net.LookupHost(host)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve: %w", err)
	}
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && matchesFamily(ip, family) {
			return ip, nil
		}
	}
	return nil, fmt.Errorf("no IPv%d address found", family)
}

// override renders the rule's routing target in the form the request path
// expects. tierName is the resolved name of the rule's tier, or "" when the rule
// targets a host directly.
//
// Expiry is passed through as a formatted string rather than being evaluated
// here, because the request path re-checks it on every packet — that is what lets
// a rule expire between syncs rather than only at sync boundaries.
func (r Rule) override(tierName string) dhcplb.Override {
	o := dhcplb.Override{Host: r.Host, Tier: tierName}
	if r.HasExpiry {
		o.Expiration = r.ExpiresAt.Format(expirationLayout)
	}
	return o
}
