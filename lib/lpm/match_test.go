/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package lpm

import (
	"net"
	"reflect"
	"testing"
)

// trieOrder drains MatchAll by never accepting, capturing the full visit order.
// Every ordering assertion in this package goes through it, because the visit
// order is the contract — not merely which value wins.
func trieOrder(tr *Trie[int], ip net.IP) []int {
	var got []int
	tr.MatchAll(ip, func(v int) bool { got = append(got, v); return false })
	return got
}

func TestMatchAllVisitsLongestPrefixFirst(t *testing.T) {
	tr := mustNew(t, 32)
	// Inserted shortest-first on purpose: the trie descends root-to-leaf, so a
	// naive implementation would report this same (wrong) order.
	for i, c := range []string{"0.0.0.0/0", "10.0.0.0/8", "10.1.0.0/16", "10.1.2.0/24", "10.1.2.5/32"} {
		if err := tr.Insert(cidr(t, c), i); err != nil {
			t.Fatalf("insert %s: %s", c, err)
		}
	}
	if got, want := trieOrder(tr, net.ParseIP("10.1.2.5")), []int{4, 3, 2, 1, 0}; !reflect.DeepEqual(got, want) {
		t.Errorf("visit order = %v, want %v", got, want)
	}
	// An address covered only by the default route.
	if got, want := trieOrder(tr, net.ParseIP("192.0.2.1")), []int{0}; !reflect.DeepEqual(got, want) {
		t.Errorf("192.0.2.1 order = %v, want %v", got, want)
	}
	// Covered by /0 and /8 but not the narrower ones.
	if got, want := trieOrder(tr, net.ParseIP("10.9.9.9")), []int{1, 0}; !reflect.DeepEqual(got, want) {
		t.Errorf("10.9.9.9 order = %v, want %v", got, want)
	}
}

func TestMatchAllV6Order(t *testing.T) {
	tr := mustNew(t, 128)
	for i, c := range []string{"::/0", "2001:db8::/32", "2001:db8:1::/48", "2001:db8:1::1/128"} {
		if err := tr.Insert(cidr(t, c), i); err != nil {
			t.Fatalf("insert %s: %s", c, err)
		}
	}
	if got, want := trieOrder(tr, net.ParseIP("2001:db8:1::1")), []int{3, 2, 1, 0}; !reflect.DeepEqual(got, want) {
		t.Errorf("visit order = %v, want %v", got, want)
	}
}

func TestMatchAllAcceptStopsTheWalk(t *testing.T) {
	tr := mustNew(t, 32)
	for i, c := range []string{"0.0.0.0/0", "10.0.0.0/8", "10.1.2.0/24"} {
		if err := tr.Insert(cidr(t, c), i); err != nil {
			t.Fatalf("insert %s: %s", c, err)
		}
	}
	ip := net.ParseIP("10.1.2.5")
	// Accepting immediately yields the most specific match.
	if v, ok := tr.MatchAll(ip, func(int) bool { return true }); !ok || v != 2 {
		t.Errorf("accept-first gave (%v,%v), want (2,true)", v, ok)
	}
	// Rejecting the /24 falls through to the /8 — the expired-override case.
	if v, ok := tr.MatchAll(ip, func(v int) bool { return v != 2 }); !ok || v != 1 {
		t.Errorf("reject-/24 gave (%v,%v), want (1,true)", v, ok)
	}
	// Rejecting everything reports no match rather than a stale value.
	if v, ok := tr.MatchAll(ip, func(int) bool { return false }); ok || v != 0 {
		t.Errorf("reject-all gave (%v,%v), want (0,false)", v, ok)
	}
	// accept must be called exactly once per candidate, in order.
	var seen []int
	tr.MatchAll(ip, func(v int) bool { seen = append(seen, v); return false })
	if want := []int{2, 1, 0}; !reflect.DeepEqual(seen, want) {
		t.Errorf("callback saw %v, want %v", seen, want)
	}
}

func TestInsertMasksHostBitsAffectsMatching(t *testing.T) {
	tr := mustNew(t, 32)
	nw := &net.IPNet{IP: net.IPv4(10, 1, 2, 5).To4(), Mask: net.CIDRMask(24, 32)}
	if err := tr.Insert(nw, 7); err != nil {
		t.Fatalf("insert: %s", err)
	}
	// Stored as 10.1.2.0/24, so any address in that /24 matches.
	if got, want := trieOrder(tr, net.ParseIP("10.1.2.99")), []int{7}; !reflect.DeepEqual(got, want) {
		t.Errorf("10.1.2.99 = %v, want %v", got, want)
	}
}

// The descent stack is a fixed [129]*node array. Build the deepest possible
// chain in each family to confirm the bound holds and ordering survives it.
func TestMaxDepthChain(t *testing.T) {
	for _, width := range []uint8{32, 128} {
		tr := mustNew(t, width)
		var ip net.IP
		if width == 32 {
			ip = net.IPv4(255, 255, 255, 255).To4()
		} else {
			ip = make(net.IP, 16)
			for i := range ip {
				ip[i] = 0xff
			}
		}
		for p := 0; p <= int(width); p++ {
			mask := net.CIDRMask(p, int(width))
			if err := tr.Insert(&net.IPNet{IP: ip.Mask(mask), Mask: mask}, p); err != nil {
				t.Fatalf("v%d insert /%d: %s", width, p, err)
			}
		}
		got := trieOrder(tr, ip)
		if len(got) != int(width)+1 {
			t.Fatalf("v%d: %d matches, want %d", width, len(got), int(width)+1)
		}
		for i, v := range got {
			if want := int(width) - i; v != want {
				t.Fatalf("v%d: match[%d]=/%d, want /%d", width, i, v, want)
			}
		}
	}
}

func TestMatchAllRejectsWrongFamilyAndNil(t *testing.T) {
	tr := mustNew(t, 32)
	if err := tr.Insert(cidr(t, "0.0.0.0/0"), 1); err != nil {
		t.Fatal(err)
	}
	if _, ok := tr.MatchAll(net.ParseIP("2001:db8::1"), func(int) bool { return true }); ok {
		t.Error("a v6 query matched a v4 trie")
	}
	if _, ok := tr.MatchAll(nil, func(int) bool { return true }); ok {
		t.Error("a nil query matched")
	}
}

func TestMatchAllOnEmptyTrie(t *testing.T) {
	tr := mustNew(t, 32)
	if _, ok := tr.MatchAll(net.ParseIP("10.0.0.1"), func(int) bool { return true }); ok {
		t.Error("empty trie reported a match")
	}
}

// MatchAll runs per packet in the relay's hot path. The fixed-size descent stack
// exists so it never allocates; this test is what stops that regressing.
func TestMatchAllZeroAllocs(t *testing.T) {
	tr := mustNew(t, 32)
	for i, c := range []string{"0.0.0.0/0", "10.0.0.0/8", "10.1.0.0/16", "10.1.2.0/24", "10.1.2.5/32"} {
		if err := tr.Insert(cidr(t, c), i); err != nil {
			t.Fatal(err)
		}
	}
	ip := net.ParseIP("10.1.2.5").To4()
	accept := func(int) bool { return false }
	if n := testing.AllocsPerRun(1000, func() { tr.MatchAll(ip, accept) }); n != 0 {
		t.Errorf("MatchAll allocated %.1f times per run, want 0", n)
	}
}
