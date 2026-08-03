/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package lpm

import (
	"net"
	"testing"
)

// key renders an IP string as a left-aligned 16-byte trie key.
func key(t *testing.T, ip string) [16]byte {
	t.Helper()
	var k [16]byte
	parsed := net.ParseIP(ip)
	if parsed == nil {
		t.Fatalf("bad IP %q", ip)
	}
	if v4 := parsed.To4(); v4 != nil {
		copy(k[:4], v4)
		return k
	}
	copy(k[:], parsed.To16())
	return k
}

// maskKey must agree with the standard library for every prefix length in both
// families. This is a differential test on purpose: hand-computed expectations
// for 161 prefix lengths would be its own source of bugs.
func TestMaskKeyMatchesNetMask(t *testing.T) {
	ip := net.IPv4(10, 200, 137, 251).To4()
	for plen := 0; plen <= 32; plen++ {
		got := key(t, ip.String())
		maskKey(&got, uint8(plen))
		var want [16]byte
		copy(want[:4], ip.Mask(net.CIDRMask(plen, 32)))
		if got != want {
			t.Errorf("/%d: maskKey gave % x, net.Mask gave % x", plen, got[:4], want[:4])
		}
	}
	v6 := net.ParseIP("2001:db8:dead:beef:0102:0304:0506:0708")
	for plen := 0; plen <= 128; plen++ {
		got := key(t, v6.String())
		maskKey(&got, uint8(plen))
		var want [16]byte
		copy(want[:], v6.Mask(net.CIDRMask(plen, 128)))
		if got != want {
			t.Errorf("v6 /%d: maskKey gave % x, net.Mask gave % x", plen, got, want)
		}
	}
}

func TestCommonPrefixLen(t *testing.T) {
	tests := []struct {
		a, b string
		max  uint8
		want uint8
	}{
		{"0.0.0.0", "0.0.0.0", 32, 32},
		{"10.0.0.0", "10.0.0.0", 32, 32},
		{"10.0.0.0", "10.0.0.1", 32, 31},
		{"10.0.0.0", "10.0.0.128", 32, 24},
		{"10.0.0.0", "10.0.1.0", 32, 23},
		{"10.0.0.0", "11.0.0.0", 32, 7},
		{"0.0.0.0", "128.0.0.0", 32, 0},
		{"10.0.0.0", "10.0.0.1", 8, 8}, // capped above the divergence
		{"10.0.0.0", "11.0.0.0", 4, 4}, // capped below the divergence
		{"10.0.0.0", "10.0.0.0", 0, 0}, // zero cap
		{"2001:db8::", "2001:db8::", 128, 128},
		{"2001:db8::", "2001:db9::", 128, 31},
		{"2001:db8::", "2001:dc8::", 128, 25},
		{"2001:db8::", "2001:db8:8000::", 128, 32},
		{"::", "8000::", 128, 0},
	}
	for _, tc := range tests {
		a, b := key(t, tc.a), key(t, tc.b)
		if got := commonPrefixLen(&a, &b, tc.max); got != tc.want {
			t.Errorf("commonPrefixLen(%s, %s, %d) = %d, want %d", tc.a, tc.b, tc.max, got, tc.want)
		}
	}
}

func TestCommonPrefixLenIsSymmetric(t *testing.T) {
	ips := []string{"0.0.0.0", "10.0.0.0", "10.0.0.1", "10.128.0.0", "255.255.255.255", "192.168.1.1"}
	for _, x := range ips {
		for _, y := range ips {
			a, b := key(t, x), key(t, y)
			if commonPrefixLen(&a, &b, 32) != commonPrefixLen(&b, &a, 32) {
				t.Errorf("commonPrefixLen not symmetric for %s / %s", x, y)
			}
		}
	}
}

func TestBitAt(t *testing.T) {
	k := key(t, "128.0.0.1") // 10000000 00000000 00000000 00000001
	if got := bitAt(&k, 0); got != 1 {
		t.Errorf("bit 0 = %d, want 1", got)
	}
	for i := uint8(1); i < 31; i++ {
		if got := bitAt(&k, i); got != 0 {
			t.Errorf("bit %d = %d, want 0", i, got)
		}
	}
	if got := bitAt(&k, 31); got != 1 {
		t.Errorf("bit 31 = %d, want 1", got)
	}
}

func TestMin8(t *testing.T) {
	for _, tc := range []struct{ a, b, want uint8 }{{0, 0, 0}, {1, 2, 1}, {2, 1, 1}, {128, 32, 32}, {32, 32, 32}} {
		if got := min8(tc.a, tc.b); got != tc.want {
			t.Errorf("min8(%d,%d)=%d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
