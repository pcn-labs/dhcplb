/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"fmt"
	"math/rand"
	"net"
	"testing"

	"github.com/insomniacslk/dhcp/dhcpv6"
	"github.com/meta/dhcplb/lib/lpm"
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

// subnetTrie builds the trie parseOverrides would produce for these rules.
func subnetTrie(t *testing.T, version int, entries ...SubnetOverride) *lpm.Trie[SubnetOverride] {
	t.Helper()
	tr, err := lpm.New[SubnetOverride](trieWidth(version))
	if err != nil {
		t.Fatalf("lpm.New: %s", err)
	}
	for _, e := range entries {
		if err := tr.Insert(e.Network, e); err != nil {
			t.Fatalf("insert %s: %s", e.Network, err)
		}
	}
	return tr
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
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.22"}},
		),
	}
	msg := &DHCPMessage{Mac: mac, GatewayIP: net.ParseIP("10.1.2.5")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.11")
}

func TestSelectSubnetLongestPrefixWins(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.1.2.0/25"), Override: Override{Host: "10.0.0.25"}},
			SubnetOverride{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8"}},
		),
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
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.0.0.0/8"), Override: Override{Tier: "tierA"}},
		),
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
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.1.2.0/25"), Override: Override{Host: "10.0.0.25", Expiration: pastExpiration}},
			SubnetOverride{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8", Expiration: futureExpiration}},
		),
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
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8"}},
		),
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
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "0.0.0.0/0"), Override: Override{Host: "10.0.0.8"}},
		),
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.IPv4zero}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.99")
}

func TestSelectNoMatchFallsThroughToLB(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "192.168.0.0/16"), Override: Override{Host: "10.0.0.8"}},
		),
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("10.5.5.5")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.99")
}

// Insertion order must not affect specificity: the trie derives it from the
// prefix, unlike the old pre-sorted slice.
func TestSelectSubnetOrderIndependent(t *testing.T) {
	for _, name := range []string{"broad-first", "specific-first"} {
		entries := []SubnetOverride{
			{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8"}},
			{Network: cidr(t, "10.1.2.0/25"), Override: Override{Host: "10.0.0.25"}},
		}
		if name == "specific-first" {
			entries[0], entries[1] = entries[1], entries[0]
		}
		cfg := &Config{
			Version:         4,
			Algorithm:       &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
			SubnetOverrides: subnetTrie(t, 4, entries...),
		}
		msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("10.1.2.5")}
		server, err := selectDestinationServer(cfg, msg)
		t.Run(name, func(t *testing.T) { assertServer(t, server, err, "10.0.0.25") })
	}
}

// A rule whose expiration cannot be parsed is skipped, exactly like an expired
// one, and the search continues to the next less-specific match.
func TestSelectUnparseableExpirationFallsThrough(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.1.2.0/25"), Override: Override{Host: "10.0.0.25", Expiration: "not a timestamp"}},
			SubnetOverride{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8"}},
		),
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("10.1.2.5")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.8")
}

// A tier that cannot be resolved drops the packet; it does not fall through to
// a less-specific rule. Pinned because the refactor could easily change it.
func TestSelectSubnetTierFailureDropsPacket(t *testing.T) {
	cfg := &Config{
		Version:     4,
		Algorithm:   &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		HostSourcer: &fakeSourcer{tiers: map[string][]*DHCPServer{}}, // tier resolves to nothing
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.1.2.0/25"), Override: Override{Tier: "missing"}},
			SubnetOverride{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8"}},
		),
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("10.1.2.5")}
	if _, err := selectDestinationServer(cfg, msg); err == nil {
		t.Fatal("expected an error when the winning rule's tier cannot be resolved, got nil")
	}
}

// A MAC override naming a tier resolves through the sourcer, like the subnet
// case. Previously untested.
func TestSelectMacOverrideTier(t *testing.T) {
	mac := mustMAC(t, "12:34:56:78:90:ab")
	tierServer := NewDHCPServer("tier-a", net.ParseIP("10.0.0.77"), 67)
	cfg := &Config{
		Version:     4,
		Algorithm:   &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		HostSourcer: &fakeSourcer{tiers: map[string][]*DHCPServer{"tierA": {tierServer}}},
		Overrides:   map[string]Override{mac.String(): {Tier: "tierA"}},
	}
	server, err := selectDestinationServer(cfg, &DHCPMessage{Mac: mac})
	assertServer(t, server, err, "10.0.0.77")
}

// The whole subnet-selection path must agree with a brute-force scan over the
// same rules, including expiry skipping.
func TestSubnetSelectionMatchesLinearOracle(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for iter := 0; iter < 200; iter++ {
		seen := map[string]bool{}
		var entries []SubnetOverride
		for i := 0; i < 1+rng.Intn(12); i++ {
			plen := rng.Intn(9) + 16 // /16../24 over a small space
			base := net.IPv4(10, 0, byte(rng.Intn(4)), 0).To4()
			mask := net.CIDRMask(plen, 32)
			nw := &net.IPNet{IP: base.Mask(mask), Mask: mask}
			if seen[nw.String()] {
				continue // duplicates are a load error, so the oracle never sees them
			}
			seen[nw.String()] = true
			exp := ""
			switch rng.Intn(3) {
			case 1:
				exp = pastExpiration
			case 2:
				exp = futureExpiration
			}
			entries = append(entries, SubnetOverride{
				Network:  nw,
				Override: Override{Host: fmt.Sprintf("10.99.0.%d", i+1), Expiration: exp},
			})
		}
		cfg := &Config{
			Version:         4,
			Algorithm:       &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
			SubnetOverrides: subnetTrie(t, 4, entries...),
		}
		gw := net.IPv4(10, 0, byte(rng.Intn(4)), byte(rng.Intn(255))).To4()

		// Brute-force reference: most specific live rule wins, else the LB server.
		want := "10.0.0.99"
		bestLen := -1
		for _, e := range entries {
			if !e.Network.Contains(gw) {
				continue
			}
			if e.Override.Expiration == pastExpiration {
				continue
			}
			if ones, _ := e.Network.Mask.Size(); ones > bestLen {
				bestLen, want = ones, e.Override.Host
			}
		}

		server, err := selectDestinationServer(cfg, &DHCPMessage{
			Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: gw,
		})
		if err != nil {
			t.Fatalf("iter %d gw %s: %s", iter, gw, err)
		}
		if server.Address.String() != want {
			t.Fatalf("iter %d gw %s: routed to %s, oracle says %s", iter, gw, server.Address, want)
		}
	}
}

// v6 subnet overrides match on the packet's source address. For a relayed
// message that is the relay; for a direct Solicit it is the client itself.
// Pinned deliberately: unlike v4's giaddr, there is no sentinel that
// distinguishes the two, so this behaviour is load-bearing and must not drift.
func TestSelectV6SubnetMatchesPeerAddress(t *testing.T) {
	cfg := &Config{
		Version:   6,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("2001:db8::99"), 547)},
		SubnetOverrides: subnetTrie(t, 6,
			SubnetOverride{Network: cidr(t, "2001:db8:1::/48"), Override: Override{Host: "2001:db8::48"}},
			SubnetOverride{Network: cidr(t, "2001:db8::/32"), Override: Override{Host: "2001:db8::32"}},
		),
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("2001:db8:1::5")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "2001:db8::48")

	// Outside every rule: load balanced.
	msg = &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("2001:dead::1")}
	server, err = selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "2001:db8::99")
}

// A link-local source, which is what a direct (non-relayed) v6 client uses,
// matches no global-prefix rule and falls through to load balancing.
func TestSelectV6LinkLocalFallsThroughToLB(t *testing.T) {
	cfg := &Config{
		Version:   6,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("2001:db8::99"), 547)},
		SubnetOverrides: subnetTrie(t, 6,
			SubnetOverride{Network: cidr(t, "2001:db8::/32"), Override: Override{Host: "2001:db8::32"}},
		),
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("fe80::1")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "2001:db8::99")
}

// The v6 unspecified address (::) is excluded by the same guard as 0.0.0.0.
func TestSelectV6UnspecifiedFallsThroughToLB(t *testing.T) {
	cfg := &Config{
		Version:   6,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("2001:db8::99"), 547)},
		SubnetOverrides: subnetTrie(t, 6,
			SubnetOverride{Network: cidr(t, "::/0"), Override: Override{Host: "2001:db8::0"}},
		),
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.IPv6unspecified}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "2001:db8::99")
}

// An exact rule for the announced CIDR beats a giaddr rule that would otherwise
// have matched. This is the whole feature.
func TestSelectCIDRBeatsGiaddr(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.0.0.0/24"), Override: Override{Host: "10.0.0.24"}},
			SubnetOverride{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8"}},
		),
	}
	// giaddr is deliberately outside the /24 and inside the /8, so the giaddr
	// stage would route to 10.0.0.8. Only the CIDR stage can produce 10.0.0.24.
	msg := &DHCPMessage{
		Mac:        mustMAC(t, "aa:bb:cc:dd:ee:ff"),
		GatewayIP:  net.ParseIP("10.9.9.9"),
		SubnetCIDR: cidr(t, "10.0.0.0/24"),
	}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.24")
}

// Exactness: a covering rule does not satisfy the CIDR stage, so the packet
// falls through and giaddr decides — which is today's behaviour.
func TestSelectCIDRNoExactRuleFallsThroughToGiaddr(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8"}},
		),
	}
	msg := &DHCPMessage{
		Mac:        mustMAC(t, "aa:bb:cc:dd:ee:ff"),
		GatewayIP:  net.ParseIP("10.0.0.1"),
		SubnetCIDR: cidr(t, "10.0.0.0/24"),
	}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.8")
}

// A rule more specific than the announced subnet is not a match either.
func TestSelectCIDRIgnoresMoreSpecificRule(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.0.0.0/25"), Override: Override{Host: "10.0.0.25"}},
		),
	}
	msg := &DHCPMessage{
		Mac:        mustMAC(t, "aa:bb:cc:dd:ee:ff"),
		GatewayIP:  net.ParseIP("172.30.0.1"),
		SubnetCIDR: cidr(t, "10.0.0.0/24"),
	}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.99")
}

// An exact lookup has nothing less specific to fall back to, so an expired rule
// ends the stage and the packet continues to giaddr.
func TestSelectCIDRExpiredFallsThroughToGiaddr(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.0.0.0/24"), Override: Override{Host: "10.0.0.24", Expiration: pastExpiration}},
			SubnetOverride{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8", Expiration: futureExpiration}},
		),
	}
	// giaddr sits only in the /8. If the CIDR stage wrongly honoured the expired
	// /24 rule the result would be 10.0.0.24, so this discriminates.
	msg := &DHCPMessage{
		Mac:        mustMAC(t, "aa:bb:cc:dd:ee:ff"),
		GatewayIP:  net.ParseIP("10.9.9.9"),
		SubnetCIDR: cidr(t, "10.0.0.0/24"),
	}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.8")
}

func TestSelectMacBeatsCIDR(t *testing.T) {
	mac := mustMAC(t, "12:34:56:78:90:ab")
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		Overrides: map[string]Override{mac.String(): {Host: "10.0.0.11"}},
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.0.0.0/24"), Override: Override{Host: "10.0.0.24"}},
		),
	}
	msg := &DHCPMessage{Mac: mac, GatewayIP: net.ParseIP("10.0.0.1"), SubnetCIDR: cidr(t, "10.0.0.0/24")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.11")
}

// A nil SubnetCIDR — every v6 packet, and every v4 packet without a usable
// option 118 — must leave selection exactly as it was.
func TestSelectNilCIDRIsInert(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.0.0.0/24"), Override: Override{Host: "10.0.0.24"}},
			SubnetOverride{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8"}},
		),
	}
	msg := &DHCPMessage{Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("10.9.9.9")}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.8")
}

// A tier target resolves through the sourcer, the same way the giaddr stage does.
func TestSelectCIDRTierUsesSourcer(t *testing.T) {
	tierServer := NewDHCPServer("tier-a", net.ParseIP("10.0.0.77"), 67)
	cfg := &Config{
		Version:     4,
		Algorithm:   &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		HostSourcer: &fakeSourcer{tiers: map[string][]*DHCPServer{"tierA": {tierServer}}},
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.0.0.0/24"), Override: Override{Tier: "tierA"}},
		),
	}
	// giaddr matches no rule at all, so tierA can only have come from the CIDR.
	msg := &DHCPMessage{
		Mac:        mustMAC(t, "aa:bb:cc:dd:ee:ff"),
		GatewayIP:  net.ParseIP("172.30.0.1"),
		SubnetCIDR: cidr(t, "10.0.0.0/24"),
	}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.77")
}

// A Config with no override source at all must not panic on the new stage.
func TestSelectCIDRWithNoOverrideSource(t *testing.T) {
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
	}
	msg := &DHCPMessage{
		Mac:        mustMAC(t, "aa:bb:cc:dd:ee:ff"),
		GatewayIP:  net.ParseIP("10.0.0.1"),
		SubnetCIDR: cidr(t, "10.0.0.0/24"),
	}
	server, err := selectDestinationServer(cfg, msg)
	assertServer(t, server, err, "10.0.0.99")
}
