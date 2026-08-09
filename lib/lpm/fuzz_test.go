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
	"reflect"
	"testing"
)

// FuzzTrieAgainstOracle reads the input as a sequence of 5-byte records: four
// address bytes plus a prefix-length byte. All but the last record become
// inserted prefixes; the last supplies the query address. The trie's full visit
// order is compared against the brute-force oracle.
func FuzzTrieAgainstOracle(f *testing.F) {
	f.Add([]byte{10, 0, 0, 0, 8, 10, 1, 2, 0, 24, 10, 1, 2, 5, 32})
	f.Add([]byte{0, 0, 0, 0, 0, 255, 255, 255, 255, 32})
	f.Add([]byte{10, 1, 2, 0, 24, 10, 1, 2, 0, 24, 10, 1, 2, 3, 0})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		const rec = 5
		if len(data) < rec*2 {
			return
		}
		tr, err := New[int](32)
		if err != nil {
			t.Fatal(err)
		}
		var entries []entry
		n := len(data) / rec
		for i := 0; i < n-1; i++ {
			b := data[i*rec : (i+1)*rec]
			mask := net.CIDRMask(int(b[4])%33, 32)
			ip := net.IPv4(b[0], b[1], b[2], b[3]).To4()
			nw := &net.IPNet{IP: ip.Mask(mask), Mask: mask}
			err := tr.Insert(nw, i)
			if errors.Is(err, ErrDuplicatePrefix) {
				continue // keep the oracle in step with the trie
			}
			if err != nil {
				t.Fatalf("Insert %s: %s", nw, err)
			}
			entries = append(entries, entry{network: nw, value: i})
		}
		q := data[(n-1)*rec:]
		ip := net.IPv4(q[0], q[1], q[2], q[3]).To4()

		// Exact lookup must agree with a linear scan for every inserted prefix
		// and for the query address taken at every prefix length.
		for _, e := range entries {
			wantV, wantOK := oracleExact(entries, e.network)
			gotV, gotOK := tr.Lookup(e.network, func(int) bool { return true })
			if gotOK != wantOK || (wantOK && gotV != wantV) {
				t.Fatalf("Lookup %s: got (%v,%v), want (%v,%v)\n  entries: %s",
					e.network, gotV, gotOK, wantV, wantOK, fmtEntries(entries))
			}
		}
		for p := 0; p <= 32; p++ {
			m := net.CIDRMask(p, 32)
			nw := &net.IPNet{IP: ip.Mask(m), Mask: m}
			wantV, wantOK := oracleExact(entries, nw)
			gotV, gotOK := tr.Lookup(nw, func(int) bool { return true })
			if gotOK != wantOK || (wantOK && gotV != wantV) {
				t.Fatalf("Lookup %s: got (%v,%v), want (%v,%v)\n  entries: %s",
					nw, gotV, gotOK, wantV, wantOK, fmtEntries(entries))
			}
		}

		want := oracleOrder(entries, ip)
		got := trieOrder(tr, ip)
		if len(want) == 0 && len(got) == 0 {
			return
		}
		if !reflect.DeepEqual(want, got) {
			t.Fatalf("ip=%s\n  trie   %v\n  oracle %v\n  entries: %s", ip, got, want, fmtEntries(entries))
		}
	})
}
