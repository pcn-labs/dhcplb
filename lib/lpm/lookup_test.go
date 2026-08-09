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

// accepting is the accept callback for tests that do not exercise rejection.
func accepting(int) bool { return true }

func TestLookupExactHit(t *testing.T) {
	tr := mustNew(t, 32)
	if err := tr.Insert(cidr(t, "10.0.0.0/24"), 24); err != nil {
		t.Fatal(err)
	}
	v, ok := tr.Lookup(cidr(t, "10.0.0.0/24"), accepting)
	if !ok || v != 24 {
		t.Fatalf("Lookup 10.0.0.0/24 = (%v,%v), want (24,true)", v, ok)
	}
}

// The whole point of Lookup: a covering rule does not satisfy an exact query.
// This is what separates it from MatchAll.
func TestLookupIgnoresCoveringPrefix(t *testing.T) {
	tr := mustNew(t, 32)
	if err := tr.Insert(cidr(t, "10.0.0.0/8"), 8); err != nil {
		t.Fatal(err)
	}
	if v, ok := tr.Lookup(cidr(t, "10.0.0.0/24"), accepting); ok {
		t.Fatalf("Lookup 10.0.0.0/24 matched covering /8 with value %d", v)
	}
	// ...while MatchAll on the same address still finds it, proving the trie
	// itself holds the rule and Lookup is what is being strict.
	if _, ok := tr.MatchAll(net.ParseIP("10.0.0.0"), accepting); !ok {
		t.Fatal("MatchAll should still find the covering /8")
	}
}

func TestLookupIgnoresMoreSpecificPrefix(t *testing.T) {
	tr := mustNew(t, 32)
	if err := tr.Insert(cidr(t, "10.0.0.0/25"), 25); err != nil {
		t.Fatal(err)
	}
	if v, ok := tr.Lookup(cidr(t, "10.0.0.0/24"), accepting); ok {
		t.Fatalf("Lookup 10.0.0.0/24 matched more-specific /25 with value %d", v)
	}
}

// Inserting two prefixes that diverge inside a shared parent creates a pure
// branch node holding no value. Looking that branch prefix up must miss.
func TestLookupBranchNodeIsNotAMatch(t *testing.T) {
	tr := mustNew(t, 32)
	if err := tr.Insert(cidr(t, "10.0.0.0/25"), 25); err != nil {
		t.Fatal(err)
	}
	if err := tr.Insert(cidr(t, "10.0.0.128/25"), 125); err != nil {
		t.Fatal(err)
	}
	if v, ok := tr.Lookup(cidr(t, "10.0.0.0/24"), accepting); ok {
		t.Fatalf("Lookup of pure branch prefix returned (%d,true)", v)
	}
	// Filling the branch node in afterwards must then hit.
	if err := tr.Insert(cidr(t, "10.0.0.0/24"), 24); err != nil {
		t.Fatal(err)
	}
	if v, ok := tr.Lookup(cidr(t, "10.0.0.0/24"), accepting); !ok || v != 24 {
		t.Fatalf("after filling branch: (%v,%v), want (24,true)", v, ok)
	}
}

// Rejecting the sole candidate is a miss — there is nothing less specific to
// fall back to inside an exact lookup.
func TestLookupRejectedCandidateIsAMiss(t *testing.T) {
	tr := mustNew(t, 32)
	if err := tr.Insert(cidr(t, "10.0.0.0/24"), 24); err != nil {
		t.Fatal(err)
	}
	if err := tr.Insert(cidr(t, "10.0.0.0/8"), 8); err != nil {
		t.Fatal(err)
	}
	v, ok := tr.Lookup(cidr(t, "10.0.0.0/24"), func(int) bool { return false })
	if ok {
		t.Fatalf("rejected candidate still reported a match: %d", v)
	}
}

// Insert discards host bits, so Lookup must canonicalise the same way.
func TestLookupMasksHostBits(t *testing.T) {
	tr := mustNew(t, 32)
	if err := tr.Insert(cidr(t, "10.0.0.0/24"), 24); err != nil {
		t.Fatal(err)
	}
	q := &net.IPNet{IP: net.ParseIP("10.0.0.5").To4(), Mask: net.CIDRMask(24, 32)}
	if v, ok := tr.Lookup(q, accepting); !ok || v != 24 {
		t.Fatalf("Lookup 10.0.0.5/24 = (%v,%v), want (24,true)", v, ok)
	}
}

func TestLookupDefaultRoute(t *testing.T) {
	tr := mustNew(t, 32)
	if err := tr.Insert(cidr(t, "0.0.0.0/0"), 0); err != nil {
		t.Fatal(err)
	}
	if v, ok := tr.Lookup(cidr(t, "0.0.0.0/0"), accepting); !ok || v != 0 {
		t.Fatalf("Lookup 0.0.0.0/0 = (%v,%v), want (0,true)", v, ok)
	}
}

func TestLookupRejectsNilAndWrongFamily(t *testing.T) {
	var nilTrie *Trie[int]
	if _, ok := nilTrie.Lookup(cidr(t, "10.0.0.0/24"), accepting); ok {
		t.Fatal("nil trie reported a match")
	}

	tr := mustNew(t, 32)
	if err := tr.Insert(cidr(t, "10.0.0.0/24"), 24); err != nil {
		t.Fatal(err)
	}
	if _, ok := tr.Lookup(nil, accepting); ok {
		t.Fatal("nil network reported a match")
	}
	if _, ok := tr.Lookup(cidr(t, "2001:db8::/32"), accepting); ok {
		t.Fatal("v6 network matched in a v4 trie")
	}
	// A mask with a hole in it is not a prefix at all.
	bad := &net.IPNet{IP: net.ParseIP("10.0.0.0").To4(), Mask: net.IPMask{255, 0, 255, 0}}
	if _, ok := tr.Lookup(bad, accepting); ok {
		t.Fatal("non-canonical mask reported a match")
	}
}

func TestLookupOnEmptyTrie(t *testing.T) {
	tr := mustNew(t, 32)
	if _, ok := tr.Lookup(cidr(t, "10.0.0.0/24"), accepting); ok {
		t.Fatal("empty trie reported a match")
	}
}

// Lookup runs per packet in the relay's hot path, like MatchAll. It must not
// allocate.
func TestLookupZeroAllocs(t *testing.T) {
	tr := mustNew(t, 32)
	for i := 0; i < 200; i++ {
		nw := &net.IPNet{
			IP:   net.IPv4(10, byte(i/256), byte(i%256), 0).To4(),
			Mask: net.CIDRMask(24, 32),
		}
		if err := tr.Insert(nw, i); err != nil {
			t.Fatal(err)
		}
	}
	q := cidr(t, "10.0.100.0/24")
	if n := testing.AllocsPerRun(100, func() {
		tr.Lookup(q, accepting)
	}); n != 0 {
		t.Fatalf("Lookup allocated %v times per run, want 0", n)
	}
}
