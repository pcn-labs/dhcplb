/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv4"
)

// discoverWith builds a DISCOVER carrying the given raw option values. A nil
// value means the option is absent.
func discoverWith(t *testing.T, selection, mask []byte) *dhcpv4.DHCPv4 {
	t.Helper()
	mac, err := net.ParseMAC("aa:bb:cc:dd:ee:ff")
	if err != nil {
		t.Fatalf("ParseMAC: %s", err)
	}
	d, err := dhcpv4.NewDiscovery(mac)
	if err != nil {
		t.Fatalf("NewDiscovery: %s", err)
	}
	if selection != nil {
		d.Options.Update(dhcpv4.OptGeneric(dhcpv4.OptionSubnetSelection, selection))
	}
	if mask != nil {
		d.Options.Update(dhcpv4.OptGeneric(dhcpv4.OptionSubnetMask, mask))
	}
	return d
}

var relayed = net.ParseIP("10.0.0.0")

func TestSubnetSelectionComposesCIDR(t *testing.T) {
	d := discoverWith(t, []byte{10, 0, 0, 0}, []byte{255, 255, 255, 0})
	got, reason := subnetSelectionCIDR(d, relayed)
	if reason != cidrOK {
		t.Fatalf("reason = %q, want %q", reason, cidrOK)
	}
	if got.String() != "10.0.0.0/24" {
		t.Fatalf("CIDR = %s, want 10.0.0.0/24", got)
	}
}

// Host bits in the announced address are discarded, so the key matches what
// Insert stored.
func TestSubnetSelectionMasksHostBits(t *testing.T) {
	d := discoverWith(t, []byte{10, 0, 0, 5}, []byte{255, 255, 255, 0})
	got, reason := subnetSelectionCIDR(d, relayed)
	if reason != cidrOK {
		t.Fatalf("reason = %q, want %q", reason, cidrOK)
	}
	if got.String() != "10.0.0.0/24" {
		t.Fatalf("CIDR = %s, want 10.0.0.0/24", got)
	}
}

func TestSubnetSelectionAbsentOption(t *testing.T) {
	d := discoverWith(t, nil, []byte{255, 255, 255, 0})
	got, reason := subnetSelectionCIDR(d, relayed)
	if got != nil || reason != cidrAbsent {
		t.Fatalf("got (%v,%q), want (nil,%q)", got, reason, cidrAbsent)
	}
}

// Option 118 without a mask names a host, not a subnet. A relay emitting one
// without the other is misconfigured, so this is surfaced rather than ignored.
func TestSubnetSelectionMissingMaskIsMalformed(t *testing.T) {
	d := discoverWith(t, []byte{10, 0, 0, 0}, nil)
	got, reason := subnetSelectionCIDR(d, relayed)
	if got != nil || reason != cidrMalformed {
		t.Fatalf("got (%v,%q), want (nil,%q)", got, reason, cidrMalformed)
	}
}

func TestSubnetSelectionRejectsWrongLengths(t *testing.T) {
	cases := []struct {
		name      string
		selection []byte
		mask      []byte
	}{
		{"short selection", []byte{10, 0, 0}, []byte{255, 255, 255, 0}},
		{"long selection", []byte{10, 0, 0, 0, 0}, []byte{255, 255, 255, 0}},
		{"short mask", []byte{10, 0, 0, 0}, []byte{255, 255, 255}},
		{"long mask", []byte{10, 0, 0, 0}, []byte{255, 255, 255, 0, 0}},
		{"empty selection", []byte{}, []byte{255, 255, 255, 0}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := discoverWith(t, c.selection, c.mask)
			got, reason := subnetSelectionCIDR(d, relayed)
			if got != nil || reason != cidrMalformed {
				t.Fatalf("got (%v,%q), want (nil,%q)", got, reason, cidrMalformed)
			}
		})
	}
}

// A mask with a hole in it does not describe a prefix.
func TestSubnetSelectionRejectsNonContiguousMask(t *testing.T) {
	d := discoverWith(t, []byte{10, 0, 0, 0}, []byte{255, 0, 255, 0})
	got, reason := subnetSelectionCIDR(d, relayed)
	if got != nil || reason != cidrMalformed {
		t.Fatalf("got (%v,%q), want (nil,%q)", got, reason, cidrMalformed)
	}
}

// The trust guard. A client can set option 118 to steer itself at a tier of its
// choosing; requiring a relay hop closes that. The guard runs after parsing so
// the case is attributable rather than invisible.
func TestSubnetSelectionRequiresRelayedPacket(t *testing.T) {
	d := discoverWith(t, []byte{10, 0, 0, 0}, []byte{255, 255, 255, 0})
	for _, giaddr := range []net.IP{nil, net.IPv4zero, net.IPv4(0, 0, 0, 0)} {
		got, reason := subnetSelectionCIDR(d, giaddr)
		if got != nil || reason != cidrNoGiaddr {
			t.Fatalf("giaddr %v: got (%v,%q), want (nil,%q)", giaddr, got, reason, cidrNoGiaddr)
		}
	}
}

// A malformed option is reported as malformed even on a non-relayed packet:
// parsing precedes the guard, and the more specific fault is the useful one.
func TestSubnetSelectionMalformedBeatsNoGiaddr(t *testing.T) {
	d := discoverWith(t, []byte{10, 0, 0}, []byte{255, 255, 255, 0})
	got, reason := subnetSelectionCIDR(d, net.IPv4zero)
	if got != nil || reason != cidrMalformed {
		t.Fatalf("got (%v,%q), want (nil,%q)", got, reason, cidrMalformed)
	}
}

func TestSubnetSelectionDefaultRoute(t *testing.T) {
	d := discoverWith(t, []byte{0, 0, 0, 0}, []byte{0, 0, 0, 0})
	got, reason := subnetSelectionCIDR(d, relayed)
	if reason != cidrOK {
		t.Fatalf("reason = %q, want %q", reason, cidrOK)
	}
	if got.String() != "0.0.0.0/0" {
		t.Fatalf("CIDR = %s, want 0.0.0.0/0", got)
	}
}
