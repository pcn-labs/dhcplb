/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"net"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

// cidrReason records why a packet did or did not yield a subnet-selection CIDR,
// so the outcome can be counted without this code owning a metrics handle.
type cidrReason string

const (
	// cidrOK means a usable CIDR was produced.
	cidrOK cidrReason = "ok"
	// cidrAbsent means the packet carried no option 118 at all. This is the
	// overwhelmingly common case and is deliberately not counted.
	cidrAbsent cidrReason = "absent"
	// cidrMalformed means option 118 was present but the pair could not be read
	// as a prefix. Always a relay fault, and worth surfacing.
	cidrMalformed cidrReason = "malformed"
	// cidrNoGiaddr means the option was well formed but arrived on a packet that
	// had not been relayed, so it is not trusted.
	cidrNoGiaddr cidrReason = "no_giaddr"
	// cidrNoExactRule means a well-formed, trusted CIDR was looked up and the
	// table held no live rule for it, so the packet fell through to giaddr. This
	// is the silent failure the counters exist for: routing succeeds, via a rule
	// the relay did not ask for. Set by the selection path, not by
	// subnetSelectionCIDR.
	cidrNoExactRule cidrReason = "no_exact_rule"
)

// subnetSelectionCIDR composes the subnet a relay named in RFC 3011 option 118
// with the option 1 mask, yielding the CIDR to route on.
//
// Every failure returns a nil network, never an error: a malformed option is a
// relay bug, and dropping the request would punish the client for it. The caller
// falls back to giaddr, which is exactly the behaviour that predates this
// function.
//
// The trust guard is applied after parsing rather than before, so that a packet
// whose option was ignored for want of a relay hop is attributable to that
// reason instead of vanishing into the absent case.
func subnetSelectionCIDR(packet *dhcpv4.DHCPv4, giaddr net.IP) (*net.IPNet, cidrReason) {
	selection := packet.GetOneOption(dhcpv4.OptionSubnetSelection)
	if selection == nil {
		return nil, cidrAbsent
	}
	if len(selection) != net.IPv4len {
		return nil, cidrMalformed
	}
	raw := packet.GetOneOption(dhcpv4.OptionSubnetMask)
	if len(raw) != net.IPv4len {
		// Covers both an absent mask and a wrong-sized one. Option 118 without a
		// mask names a host, not a subnet.
		return nil, cidrMalformed
	}
	mask := net.IPMask(raw)
	if _, bits := mask.Size(); bits == 0 {
		// Size reports (0, 0) for a mask that is not a run of ones. An all-zero
		// mask is a run of zero ones and reports (0, 32), so the default route
		// survives this check.
		return nil, cidrMalformed
	}
	if giaddr == nil || giaddr.IsUnspecified() {
		return nil, cidrNoGiaddr
	}
	addr := net.IP(selection)
	return &net.IPNet{IP: addr.Mask(mask), Mask: mask}, cidrOK
}
