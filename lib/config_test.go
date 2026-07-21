/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"testing"
)

// prefixLen returns the CIDR prefix length of a parsed subnet override.
func prefixLen(t *testing.T, so SubnetOverride) int {
	t.Helper()
	ones, _ := so.Network.Mask.Size()
	return ones
}

func TestParseOverridesLongestPrefixFirst(t *testing.T) {
	j := []byte(`{
		"v4_subnets": [
			{"subnet": "10.0.0.0/8", "tier": "broad"},
			{"subnet": "10.1.2.0/25", "host": "10.0.0.3"},
			{"subnet": "192.168.1.0/24", "host": "10.0.0.2"}
		]
	}`)
	_, subnets, err := parseOverrides(j, 4)
	if err != nil {
		t.Fatalf("parseOverrides returned error: %s", err)
	}
	if len(subnets) != 3 {
		t.Fatalf("expected 3 subnet overrides, got %d", len(subnets))
	}
	// Must be sorted longest-prefix-first: /25, /24, /8.
	want := []int{25, 24, 8}
	for i, w := range want {
		if got := prefixLen(t, subnets[i]); got != w {
			t.Errorf("subnet[%d]: expected /%d, got /%d", i, w, got)
		}
	}
}

func TestParseOverridesStableTieBreak(t *testing.T) {
	// Three /24s with equal prefix length must retain their input order so that
	// the first rule in the file wins on ties (deterministic across reloads).
	j := []byte(`{
		"v4_subnets": [
			{"subnet": "192.168.1.0/24", "host": "10.0.0.1"},
			{"subnet": "192.168.2.0/24", "host": "10.0.0.2"},
			{"subnet": "192.168.3.0/24", "host": "10.0.0.3"}
		]
	}`)
	_, subnets, err := parseOverrides(j, 4)
	if err != nil {
		t.Fatalf("parseOverrides returned error: %s", err)
	}
	want := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	for i, w := range want {
		if got := subnets[i].Override.Host; got != w {
			t.Errorf("subnet[%d]: expected host %s, got %s", i, w, got)
		}
	}
}

func TestParseOverridesVersionSelection(t *testing.T) {
	j := []byte(`{
		"v4": {"12:34:56:78:90:ab": {"host": "10.0.0.1"}},
		"v4_subnets": [{"subnet": "10.0.0.0/8", "host": "10.0.0.2"}],
		"v6": {"de:ad:be:ef:00:01": {"host": "2001:db8::1"}},
		"v6_subnets": [{"subnet": "2001:db8::/32", "host": "2001:db8::2"}]
	}`)

	macV4, subV4, err := parseOverrides(j, 4)
	if err != nil {
		t.Fatalf("v4 parseOverrides error: %s", err)
	}
	if _, ok := macV4["12:34:56:78:90:ab"]; !ok {
		t.Errorf("v4 MAC override missing")
	}
	if len(subV4) != 1 {
		t.Errorf("expected 1 v4 subnet, got %d", len(subV4))
	}

	macV6, subV6, err := parseOverrides(j, 6)
	if err != nil {
		t.Fatalf("v6 parseOverrides error: %s", err)
	}
	if _, ok := macV6["de:ad:be:ef:00:01"]; !ok {
		t.Errorf("v6 MAC override missing")
	}
	if len(subV6) != 1 {
		t.Errorf("expected 1 v6 subnet, got %d", len(subV6))
	}
}

func TestParseOverridesInvalidCIDR(t *testing.T) {
	j := []byte(`{"v4_subnets": [{"subnet": "not-a-subnet", "host": "10.0.0.1"}]}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Fatal("expected error for invalid CIDR, got nil")
	}
}

func TestParseOverridesRejectsSubnetWithoutHostOrTier(t *testing.T) {
	j := []byte(`{"v4_subnets": [{"subnet": "10.0.0.0/8"}]}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Fatal("expected error for subnet override with neither host nor tier, got nil")
	}
}

func TestParseOverridesRejectsMacWithoutHostOrTier(t *testing.T) {
	j := []byte(`{"v4": {"12:34:56:78:90:ab": {}}}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Fatal("expected error for MAC override with neither host nor tier, got nil")
	}
}

func TestParseOverridesRejectsBadHostIP(t *testing.T) {
	j := []byte(`{"v4_subnets": [{"subnet": "10.0.0.0/8", "host": "10.0.0.300"}]}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Fatal("expected error for unparseable host IP, got nil")
	}
}
