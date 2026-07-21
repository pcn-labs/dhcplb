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

	"github.com/insomniacslk/dhcp/dhcpv6"
)

const (
	pastExpiration   = "2000/01/01 00:00 +0000"
	futureExpiration = "2099/01/01 00:00 +0000"
)

// fakeAlgo is a minimal DHCPBalancingAlgorithm for exercising the override
// selection logic without any real hashing. SelectRatioBasedDhcpServer stands
// in for the load-balanced fallback; SelectServerFromList (used by tier
// overrides) deterministically returns the first server in the list.
type fakeAlgo struct {
	lbServer *DHCPServer
}

func (f *fakeAlgo) SelectServerFromList(list []*DHCPServer, _ *DHCPMessage) (*DHCPServer, error) {
	return list[0], nil
}
func (f *fakeAlgo) SelectRatioBasedDhcpServer(_ *DHCPMessage) (*DHCPServer, error) {
	return f.lbServer, nil
}
func (f *fakeAlgo) UpdateStableServerList(_ []*DHCPServer) error { return nil }
func (f *fakeAlgo) UpdateRCServerList(_ []*DHCPServer) error     { return nil }
func (f *fakeAlgo) SetRCRatio(_ uint32)                          {}
func (f *fakeAlgo) ValidateRelayReply(_ *net.UDPAddr, _ dhcpv6.DHCPv6) error {
	return nil
}
func (f *fakeAlgo) Name() string { return "fake" }

// fakeSourcer resolves tiers from a preset map.
type fakeSourcer struct {
	tiers map[string][]*DHCPServer
}

func (f *fakeSourcer) GetStableServers() ([]*DHCPServer, error) { return nil, nil }
func (f *fakeSourcer) GetRCServers() ([]*DHCPServer, error)     { return nil, nil }
func (f *fakeSourcer) GetServersFromTier(tier string) ([]*DHCPServer, error) {
	return f.tiers[tier], nil
}

func cidr(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatalf("bad CIDR %q: %s", s, err)
	}
	return n
}

func mustMAC(t *testing.T, s string) net.HardwareAddr {
	t.Helper()
	m, err := net.ParseMAC(s)
	if err != nil {
		t.Fatalf("bad MAC %q: %s", s, err)
	}
	return m
}

// assertServer checks the selected server has the expected address (or is nil).
func assertServer(t *testing.T, got *DHCPServer, gotErr error, wantIP string) {
	t.Helper()
	if gotErr != nil {
		t.Fatalf("selectDestinationServer returned error: %s", gotErr)
	}
	if got == nil {
		t.Fatalf("expected server %s, got nil", wantIP)
	}
	if got.Address.String() != wantIP {
		t.Fatalf("expected server %s, got %s", wantIP, got.Address)
	}
}

func TestSelectMacOverrideHost(t *testing.T) {
	mac := mustMAC(t, "12:34:56:78:90:ab")
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		Overrides: map[string]Override{mac.String(): {Host: "10.0.0.11"}},
	}
	server, err := selectDestinationServer(cfg, &DHCPMessage{Mac: mac})
	assertServer(t, server, err, "10.0.0.11")
}

func TestSelectMacBeatsSubnet(t *testing.T) {
	mac := mustMAC(t, "12:34:56:78:90:ab")
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		Overrides: map[string]Override{mac.String(): {Host: "10.0.0.11"}},
		SubnetOverrides: []SubnetOverride{
			{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.22"}},
		},
	}
	msg := &DHCPMessage{Mac: mac, GatewayIP: net.ParseIP("10.1.2.5")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.11")
}

func TestSelectSubnetLongestPrefixWins(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		// Pre-sorted longest-prefix-first, as parseOverrides produces.
		SubnetOverrides: []SubnetOverride{
			{Network: cidr(t, "10.1.2.0/25"), Override: Override{Host: "10.0.0.25"}},
			{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8"}},
		},
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("10.1.2.5")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.25")
}

func TestSelectSubnetTierUsesSourcer(t *testing.T) {
	tierServer := NewDHCPServer("tier-a", net.ParseIP("10.0.0.77"), 67)
	cfg := &Config{
		Version:     4,
		Algorithm:   &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		HostSourcer: &fakeSourcer{tiers: map[string][]*DHCPServer{"tierA": {tierServer}}},
		SubnetOverrides: []SubnetOverride{
			{Network: cidr(t, "10.0.0.0/8"), Override: Override{Tier: "tierA"}},
		},
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("10.5.5.5")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.77")
}

// Proves fix #1: an expired most-specific subnet must not abort the search — a
// less-specific matching subnet still applies.
func TestSelectExpiredSubnetFallsThroughToLessSpecific(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		SubnetOverrides: []SubnetOverride{
			{Network: cidr(t, "10.1.2.0/25"), Override: Override{Host: "10.0.0.25", Expiration: pastExpiration}},
			{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8", Expiration: futureExpiration}},
		},
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("10.1.2.5")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.8")
}

func TestSelectExpiredMacFallsThroughToSubnet(t *testing.T) {
	mac := mustMAC(t, "12:34:56:78:90:ab")
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		Overrides: map[string]Override{mac.String(): {Host: "10.0.0.11", Expiration: pastExpiration}},
		SubnetOverrides: []SubnetOverride{
			{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8"}},
		},
	}
	msg := &DHCPMessage{Mac: mac, GatewayIP: net.ParseIP("10.5.5.5")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.8")
}

// Proves fix #2: an unspecified giaddr (non-relayed DHCPv4 packet) must not
// match subnet rules, even a 0.0.0.0/0 catch-all — it falls through to LB.
func TestSelectUnspecifiedGatewayFallsThroughToLB(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		SubnetOverrides: []SubnetOverride{
			{Network: cidr(t, "0.0.0.0/0"), Override: Override{Host: "10.0.0.8"}},
		},
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.IPv4zero}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.99")
}

func TestSelectNoMatchFallsThroughToLB(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		SubnetOverrides: []SubnetOverride{
			{Network: cidr(t, "192.168.0.0/16"), Override: Override{Host: "10.0.0.8"}},
		},
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("10.5.5.5")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.99")
}
