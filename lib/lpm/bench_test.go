/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package lpm

import (
	"fmt"
	"net"
	"sort"
	"testing"
)

// buildLinear reproduces the pre-trie representation: a slice sorted
// longest-prefix-first and scanned front to back.
func buildLinear(tb testing.TB, n int) []entry {
	tb.Helper()
	out := make([]entry, 0, n)
	for i := 0; i < n; i++ {
		_, nw, err := net.ParseCIDR(fmt.Sprintf("10.%d.%d.0/24", i/256, i%256))
		if err != nil {
			tb.Fatal(err)
		}
		out = append(out, entry{network: nw, value: i})
	}
	sort.SliceStable(out, func(i, j int) bool {
		oi, _ := out[i].network.Mask.Size()
		oj, _ := out[j].network.Mask.Size()
		return oi > oj
	})
	return out
}

func buildTrie(tb testing.TB, n int) *Trie[int] {
	tb.Helper()
	tr, err := New[int](32)
	if err != nil {
		tb.Fatal(err)
	}
	for i, e := range buildLinear(tb, n) {
		if err := tr.Insert(e.network, i); err != nil {
			tb.Fatal(err)
		}
	}
	return tr
}

var benchSizes = []int{10, 100, 1000, 10000}

// The linear scan's worst case: nothing matches, so it walks every entry. This
// is also its most common case in production, since unmatched packets are the
// ones that fall through to load balancing.
func BenchmarkLinearNoMatch(b *testing.B) {
	ip := net.ParseIP("172.30.0.5").To4()
	for _, n := range benchSizes {
		entries := buildLinear(b, n)
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				for j := range entries {
					if entries[j].network.Contains(ip) {
						break
					}
				}
			}
		})
	}
}

func BenchmarkTrieNoMatch(b *testing.B) {
	ip := net.ParseIP("172.30.0.5").To4()
	accept := func(int) bool { return true }
	for _, n := range benchSizes {
		tr := buildTrie(b, n)
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				tr.MatchAll(ip, accept)
			}
		})
	}
}

func BenchmarkTrieMatch(b *testing.B) {
	ip := net.ParseIP("10.20.30.5").To4()
	accept := func(int) bool { return true }
	for _, n := range benchSizes {
		tr := buildTrie(b, n)
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				tr.MatchAll(ip, accept)
			}
		})
	}
}

// Depth is the only axis lookup cost actually depends on, and the flat /24
// fixtures above cannot show it: they are all shallow. A fully nested chain
// /0../D isolates it.
func BenchmarkTrieByDepth(b *testing.B) {
	accept := func(int) bool { return true }
	for _, depth := range []int{1, 4, 8, 16, 24, 32} {
		tr, err := New[int](32)
		if err != nil {
			b.Fatal(err)
		}
		ip := net.IPv4(255, 255, 255, 255).To4()
		for p := 0; p <= depth; p++ {
			mask := net.CIDRMask(p, 32)
			if err := tr.Insert(&net.IPNet{IP: ip.Mask(mask), Mask: mask}, p); err != nil {
				b.Fatal(err)
			}
		}
		b.Run(fmt.Sprintf("depth%d", depth), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				tr.MatchAll(ip, accept)
			}
		})
	}
}
