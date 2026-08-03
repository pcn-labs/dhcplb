/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package lpm

import (
	"errors"
	"net"
	"testing"
)

func cidr(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatalf("bad CIDR %q: %s", s, err)
	}
	return n
}

func mustNew(t *testing.T, w uint8) *Trie[int] {
	t.Helper()
	tr, err := New[int](w)
	if err != nil {
		t.Fatalf("New(%d): %s", w, err)
	}
	return tr
}

func TestNewRejectsBadWidth(t *testing.T) {
	for _, w := range []uint8{0, 1, 31, 33, 64, 127, 129} {
		if _, err := New[int](w); err == nil {
			t.Errorf("New(%d) was accepted, want an error", w)
		}
	}
	for _, w := range []uint8{32, 128} {
		if _, err := New[int](w); err != nil {
			t.Errorf("New(%d) rejected: %s", w, err)
		}
	}
}

func TestLenCountsInsertedPrefixes(t *testing.T) {
	tr := mustNew(t, 32)
	if tr.Len() != 0 {
		t.Fatalf("Len()=%d on a fresh trie, want 0", tr.Len())
	}
	for i, c := range []string{"10.0.0.0/8", "10.1.2.0/24", "192.168.0.0/16"} {
		if err := tr.Insert(cidr(t, c), i); err != nil {
			t.Fatalf("insert %s: %s", c, err)
		}
	}
	if tr.Len() != 3 {
		t.Errorf("Len()=%d, want 3", tr.Len())
	}
}

func TestInsertRejectsDuplicatePrefix(t *testing.T) {
	tr := mustNew(t, 32)
	if err := tr.Insert(cidr(t, "10.1.2.0/24"), 1); err != nil {
		t.Fatalf("first insert: %s", err)
	}
	err := tr.Insert(cidr(t, "10.1.2.0/24"), 2)
	if err == nil {
		t.Fatal("duplicate prefix accepted, want an error")
	}
	if !errors.Is(err, ErrDuplicatePrefix) {
		t.Errorf("error %v does not wrap ErrDuplicatePrefix", err)
	}
	if tr.Len() != 1 {
		t.Errorf("Len()=%d after a rejected duplicate, want 1", tr.Len())
	}
}

// Duplicate detection is on the masked prefix, so entries differing only in
// host bits collide: 10.1.2.5/24 and 10.1.2.0/24 are the same rule.
func TestInsertRejectsDuplicateAfterMasking(t *testing.T) {
	tr := mustNew(t, 32)
	if err := tr.Insert(&net.IPNet{IP: net.IPv4(10, 1, 2, 0).To4(), Mask: net.CIDRMask(24, 32)}, 1); err != nil {
		t.Fatalf("first insert: %s", err)
	}
	err := tr.Insert(&net.IPNet{IP: net.IPv4(10, 1, 2, 5).To4(), Mask: net.CIDRMask(24, 32)}, 2)
	if !errors.Is(err, ErrDuplicatePrefix) {
		t.Errorf("got %v, want ErrDuplicatePrefix", err)
	}
}

// Splitting a node creates a pure branch node holding no value. Inserting that
// branch node's own prefix afterwards must succeed — it is not a duplicate.
// This is the subtle case the `set` flag exists for.
func TestInsertIntoSplitBranchNode(t *testing.T) {
	tr := mustNew(t, 32)
	// These two diverge inside 10.1.0.0/16, forcing a split that leaves an
	// unset branch node.
	if err := tr.Insert(cidr(t, "10.1.2.0/24"), 1); err != nil {
		t.Fatal(err)
	}
	if err := tr.Insert(cidr(t, "10.1.3.0/24"), 2); err != nil {
		t.Fatal(err)
	}
	// Now insert a prefix that lands on a branch point.
	if err := tr.Insert(cidr(t, "10.1.0.0/16"), 3); err != nil {
		t.Fatalf("inserting a split branch point: %s", err)
	}
	if tr.Len() != 3 {
		t.Errorf("Len()=%d, want 3", tr.Len())
	}
	// And it is a duplicate the second time.
	if err := tr.Insert(cidr(t, "10.1.0.0/16"), 4); !errors.Is(err, ErrDuplicatePrefix) {
		t.Errorf("re-inserting gave %v, want ErrDuplicatePrefix", err)
	}
}

func TestFamilyGateRejectsWrongWidth(t *testing.T) {
	v4 := mustNew(t, 32)
	if err := v4.Insert(cidr(t, "2001:db8::/32"), 1); err == nil {
		t.Error("v6 prefix accepted into a v4 trie")
	}
	v6 := mustNew(t, 128)
	if err := v6.Insert(cidr(t, "10.0.0.0/8"), 1); err == nil {
		t.Error("v4 prefix accepted into a v6 trie")
	}
	// A v4-mapped v6 prefix has a 16-byte mask and must remain insertable.
	if err := v6.Insert(cidr(t, "::ffff:0:0/96"), 1); err != nil {
		t.Errorf("::ffff:0:0/96 rejected from a v6 trie: %s", err)
	}
}

func TestInsertRejectsBadNetworks(t *testing.T) {
	tr := mustNew(t, 32)
	if err := tr.Insert(nil, 1); err == nil {
		t.Error("nil network accepted")
	}
	// Non-contiguous masks are meaningless as prefixes; Mask.Size reports (0,0).
	nw := &net.IPNet{IP: net.IPv4(10, 0, 0, 0).To4(), Mask: net.IPMask{0xff, 0x00, 0xff, 0x00}}
	if err := tr.Insert(nw, 1); err == nil {
		t.Error("non-contiguous mask accepted")
	}
	if tr.Len() != 0 {
		t.Errorf("Len()=%d after only failed inserts, want 0", tr.Len())
	}
}
