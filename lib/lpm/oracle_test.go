/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package lpm

import (
	"errors"
	"fmt"
	"math/rand"
	"net"
	"reflect"
	"sort"
	"testing"
)

type entry struct {
	network *net.IPNet
	value   int
}

// oracleOrder is the obviously-correct reference: filter by Contains, then sort
// longest-prefix-first with a stable sort so equal prefixes keep insertion
// order. Deliberately the same shape as the pre-trie implementation.
func oracleOrder(entries []entry, ip net.IP) []int {
	var m []entry
	for _, e := range entries {
		if e.network.Contains(ip) {
			m = append(m, e)
		}
	}
	sort.SliceStable(m, func(i, j int) bool {
		oi, _ := m[i].network.Mask.Size()
		oj, _ := m[j].network.Mask.Size()
		return oi > oj
	})
	out := make([]int, 0, len(m))
	for _, e := range m {
		out = append(out, e.value)
	}
	return out
}

// oracleExact is the obviously-correct reference for Lookup. Insert rejects
// duplicates, so at most one entry can have a given prefix: a linear scan for an
// equal network is the whole answer.
func oracleExact(entries []entry, network *net.IPNet) (int, bool) {
	want, _ := network.Mask.Size()
	for _, e := range entries {
		got, _ := e.network.Mask.Size()
		if got == want && e.network.IP.Equal(network.IP) {
			return e.value, true
		}
	}
	return 0, false
}

func fmtEntries(entries []entry) string {
	s := ""
	for _, e := range entries {
		s += fmt.Sprintf("[%d]=%s ", e.value, e.network)
	}
	return s
}

type gen struct {
	rng   *rand.Rand
	width uint8
}

// randIP draws from a deliberately tiny address space so that nesting,
// overlapping, and duplicate prefixes occur constantly rather than by luck.
func (g *gen) randIP() net.IP {
	if g.width == 32 {
		return net.IPv4(10, 0, byte(g.rng.Intn(4)), byte(g.rng.Intn(16))).To4()
	}
	ip := make(net.IP, 16)
	ip[0], ip[1] = 0x20, 0x01
	ip[2] = byte(g.rng.Intn(4))
	ip[15] = byte(g.rng.Intn(16))
	return ip
}

func (g *gen) randPrefix() *net.IPNet {
	plen := g.rng.Intn(int(g.width) + 1)
	mask := net.CIDRMask(plen, int(g.width))
	return &net.IPNet{IP: g.randIP().Mask(mask), Mask: mask}
}

func TestPropertyMatchesOracle(t *testing.T) {
	totalDupes := 0
	for _, width := range []uint8{32, 128} {
		for seed := int64(0); seed < 300; seed++ {
			seed, width := seed, width
			t.Run(fmt.Sprintf("v%d/seed%d", width, seed), func(t *testing.T) {
				g := &gen{rng: rand.New(rand.NewSource(seed)), width: width}
				tr := mustNew(t, width)
				var entries []entry
				for i := 0; i < 1+g.rng.Intn(60); i++ {
					nw := g.randPrefix()
					err := tr.Insert(nw, i)
					if errors.Is(err, ErrDuplicatePrefix) {
						// The tiny address space makes collisions frequent. Skip
						// them so the oracle stays in step with the trie.
						totalDupes++
						continue
					}
					if err != nil {
						t.Fatalf("Insert %s: %s", nw, err)
					}
					entries = append(entries, entry{network: nw, value: i})
				}
				if tr.Len() != len(entries) {
					t.Fatalf("Len()=%d, inserted %d", tr.Len(), len(entries))
				}

				// Random addresses plus every prefix's own base address, which is
				// where off-by-one boundary bugs live.
				var queries []net.IP
				for i := 0; i < 40; i++ {
					queries = append(queries, g.randIP())
				}
				for _, e := range entries {
					queries = append(queries, e.network.IP)
				}

				for _, ip := range queries {
					want := oracleOrder(entries, ip)
					got := trieOrder(tr, ip)
					if len(want) == 0 && len(got) == 0 {
						continue
					}
					if !reflect.DeepEqual(want, got) {
						t.Fatalf("ip=%s\n  trie   %v\n  oracle %v\n  entries: %s",
							ip, got, want, fmtEntries(entries))
					}
					// Accepting the k-th candidate must return exactly that value,
					// for every k. This is the expired-override fallthrough.
					for k := range want {
						k := k
						seen := 0
						v, ok := tr.MatchAll(ip, func(int) bool {
							defer func() { seen++ }()
							return seen == k
						})
						if !ok || v != want[k] {
							t.Fatalf("ip=%s accept-at-%d: got (%v,%v), want (%v,true)", ip, k, v, ok, want[k])
						}
					}
					if _, ok := tr.MatchAll(ip, func(int) bool { return false }); ok {
						t.Fatalf("ip=%s: reject-all still reported a match", ip)
					}
				}

				// Lookup against the same entry set. Query every inserted prefix
				// (each must hit) plus every prefix at one bit shorter and one bit
				// longer, where an off-by-one in the descent would show up.
				var exact []*net.IPNet
				for _, e := range entries {
					exact = append(exact, e.network)
					ones, _ := e.network.Mask.Size()
					for _, d := range []int{-1, 1} {
						p := ones + d
						if p < 0 || p > int(width) {
							continue
						}
						m := net.CIDRMask(p, int(width))
						exact = append(exact, &net.IPNet{IP: e.network.IP.Mask(m), Mask: m})
					}
				}
				for _, nw := range exact {
					wantV, wantOK := oracleExact(entries, nw)
					gotV, gotOK := tr.Lookup(nw, func(int) bool { return true })
					if gotOK != wantOK || (wantOK && gotV != wantV) {
						t.Fatalf("Lookup %s: got (%v,%v), want (%v,%v)\n  entries: %s",
							nw, gotV, gotOK, wantV, wantOK, fmtEntries(entries))
					}
					// Rejecting must turn any hit into a miss.
					if _, ok := tr.Lookup(nw, func(int) bool { return false }); ok {
						t.Fatalf("Lookup %s: reject-all still reported a match", nw)
					}
				}
			})
		}
	}
	// The generator draws from a tiny address space precisely so duplicate
	// prefixes occur. If none did, the duplicate-rejection path went untested
	// and this test is weaker than it looks.
	if totalDupes == 0 {
		t.Error("no duplicate prefixes were generated; duplicate rejection went unexercised")
	}
	t.Logf("duplicate prefixes rejected during generation: %d", totalDupes)
}
