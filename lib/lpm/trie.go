/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

// Package lpm provides a longest-prefix-match trie over IP prefixes.
package lpm

import (
	"errors"
	"fmt"
	"math/bits"
	"net"
)

// maxDepth bounds the number of nodes on any root-to-leaf path. Each node on a
// path has a strictly greater prefix length than its parent, and prefix lengths
// range over 0..128, so a path can hold at most 129 nodes.
const maxDepth = 129

type node[V any] struct {
	key   [16]byte
	plen  uint8
	value V
	// set distinguishes a node holding an inserted prefix from a pure branch
	// node created by a split.
	set   bool
	child [2]*node[V]
}

// Trie is a PATRICIA (path-compressed binary radix) trie keyed on IP prefixes
// of a single address family.
type Trie[V any] struct {
	root  *node[V]
	width uint8
	n     int
}

// New returns an empty trie for the given key width in bits: 32 for IPv4, 128
// for IPv6.
func New[V any](width uint8) (*Trie[V], error) {
	if width != 32 && width != 128 {
		return nil, fmt.Errorf("width must be 32 or 128, not %d", width)
	}
	return &Trie[V]{width: width}, nil
}

// ErrDuplicatePrefix is returned by Insert when the prefix is already present.
var ErrDuplicatePrefix = errors.New("duplicate prefix")

// Len returns the number of prefixes held.
// A nil trie is empty rather than a panic: a *Trie stored in an interface is a
// non-nil interface value, so a nil-check by the caller cannot catch it.
func (t *Trie[V]) Len() int {
	if t == nil {
		return 0
	}
	return t.n
}

// normalize renders ip as a left-aligned key of the trie's width.
func (t *Trie[V]) normalize(ip net.IP) ([16]byte, bool) {
	var k [16]byte
	if t.width == 32 {
		v4 := ip.To4()
		if v4 == nil {
			return k, false
		}
		copy(k[:4], v4)
		return k, true
	}
	v6 := ip.To16()
	if v6 == nil {
		return k, false
	}
	copy(k[:], v6)
	return k, true
}

// Insert adds network with the given value. Host bits beyond the mask are
// ignored, so 10.1.2.5/24 and 10.1.2.0/24 are the same prefix. Inserting a
// prefix that is already present returns an error wrapping ErrDuplicatePrefix:
// duplicates would make lookup linear in the number of rules, and there is no
// non-arbitrary way to choose between two rules of identical specificity.
func (t *Trie[V]) Insert(network *net.IPNet, value V) error {
	if network == nil {
		return fmt.Errorf("nil network")
	}
	ones, total := network.Mask.Size()
	if total == 0 {
		return fmt.Errorf("non-canonical mask on %s", network)
	}
	// The mask width is the address family: 32 for a v4 CIDR, 128 for a v6 one.
	if uint8(total) != t.width {
		return fmt.Errorf("network %s is not a /%d-width prefix", network, t.width)
	}
	key, ok := t.normalize(network.IP)
	if !ok {
		return fmt.Errorf("address %s does not match trie width %d", network.IP, t.width)
	}
	plen := uint8(ones)
	maskKey(&key, plen)
	if err := t.insert(key, plen, value); err != nil {
		return fmt.Errorf("network %s: %w", network, err)
	}
	t.n++
	return nil
}

func (t *Trie[V]) insert(key [16]byte, plen uint8, value V) error {
	cur := &t.root
	for {
		n := *cur
		if n == nil {
			*cur = &node[V]{key: key, plen: plen, value: value, set: true}
			return nil
		}
		cpl := commonPrefixLen(&n.key, &key, min8(n.plen, plen))
		switch {
		case cpl == n.plen && n.plen == plen:
			// Same prefix. A pure branch node left by an earlier split can be
			// filled in; an already-populated node is a duplicate.
			if n.set {
				return ErrDuplicatePrefix
			}
			n.value, n.set = value, true
			return nil
		case cpl == n.plen:
			// key sits strictly below n; descend.
			cur = &n.child[bitAt(&key, n.plen)]
		default:
			// Diverges inside n's prefix: split at cpl.
			parent := &node[V]{key: n.key, plen: cpl}
			maskKey(&parent.key, cpl)
			parent.child[bitAt(&n.key, cpl)] = n
			if cpl == plen {
				parent.value, parent.set = value, true
			} else {
				parent.child[bitAt(&key, cpl)] = &node[V]{key: key, plen: plen, value: value, set: true}
			}
			*cur = parent
			return nil
		}
	}
}

// MatchAll visits every prefix containing ip, longest-prefix-first, calling
// accept for each stored value. The first value for which accept returns true is
// returned. If nothing is accepted, MatchAll returns the zero value and false.
//
// The accept callback exists so callers can reject a candidate — an expired
// override, say — and have the search continue to the next less-specific match.
//
// Because Insert rejects duplicate prefixes there is at most one value per
// prefix length, so accept is called at most width+1 times. MatchAll performs
// no heap allocation.
func (t *Trie[V]) MatchAll(ip net.IP, accept func(V) bool) (V, bool) {
	var zero V
	if t == nil {
		return zero, false
	}
	key, ok := t.normalize(ip)
	if !ok {
		return zero, false
	}
	// Collect the matching nodes along the descent, then unwind so the deepest
	// (longest) prefix is considered first. A fixed-size array keeps this
	// allocation-free; maxDepth is the proven bound on path length.
	var stack [maxDepth]*node[V]
	depth := 0
	for n := t.root; n != nil; {
		if commonPrefixLen(&n.key, &key, n.plen) != n.plen {
			break
		}
		if n.set {
			stack[depth] = n
			depth++
		}
		if n.plen >= t.width {
			break
		}
		n = n.child[bitAt(&key, n.plen)]
	}
	for i := depth - 1; i >= 0; i-- {
		if v := stack[i].value; accept(v) {
			return v, true
		}
	}
	return zero, false
}

// Lookup returns the value stored at exactly network. Unlike MatchAll it
// considers no other prefix: a shorter rule containing network is not a match,
// and neither is a longer one inside it.
//
// accept carries the same meaning as in MatchAll — an expired rule, say, can be
// rejected. Because an exact lookup has nothing less specific to fall back to,
// rejecting the candidate makes the lookup a miss rather than continuing a walk.
//
// Host bits beyond the mask are ignored, matching Insert, so 10.0.0.5/24 and
// 10.0.0.0/24 are the same query. Lookup performs no heap allocation.
func (t *Trie[V]) Lookup(network *net.IPNet, accept func(V) bool) (V, bool) {
	var zero V
	if t == nil || network == nil {
		return zero, false
	}
	ones, total := network.Mask.Size()
	// Size reports (0, 0) for a mask that is not a run of ones, which is not a
	// prefix; a width mismatch means the wrong address family.
	if total == 0 || uint8(total) != t.width {
		return zero, false
	}
	key, ok := t.normalize(network.IP)
	if !ok {
		return zero, false
	}
	plen := uint8(ones)
	maskKey(&key, plen)

	for n := t.root; n != nil; {
		// Past the target length, or diverging inside this node's prefix: path
		// compression means the exact node simply does not exist.
		if n.plen > plen || commonPrefixLen(&n.key, &key, n.plen) != n.plen {
			return zero, false
		}
		if n.plen == plen {
			// A pure branch node left by a split holds no rule.
			if !n.set || !accept(n.value) {
				return zero, false
			}
			return n.value, true
		}
		// n.plen < plen <= width, so bitAt is always in range.
		n = n.child[bitAt(&key, n.plen)]
	}
	return zero, false
}

// maskKey zeroes every bit at or beyond position plen.
func maskKey(key *[16]byte, plen uint8) {
	i := int(plen / 8)
	if r := plen % 8; r != 0 {
		key[i] &= ^byte(0) << (8 - r)
		i++
	}
	for ; i < 16; i++ {
		key[i] = 0
	}
}

// commonPrefixLen returns the number of leading bits a and b share, capped at max.
func commonPrefixLen(a, b *[16]byte, max uint8) uint8 {
	var n uint8
	for i := 0; i < 16 && n < max; i++ {
		if a[i] == b[i] {
			n += 8
			continue
		}
		n += uint8(bits.LeadingZeros8(a[i] ^ b[i]))
		break
	}
	if n > max {
		n = max
	}
	return n
}

// bitAt returns bit i of key, counting from the most significant bit of byte 0.
func bitAt(key *[16]byte, i uint8) int {
	return int(key[i/8]>>(7-i%8)) & 1
}

func min8(a, b uint8) uint8 {
	if a < b {
		return a
	}
	return b
}
