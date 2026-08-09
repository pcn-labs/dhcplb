/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"net"
	"testing"

	"github.com/meta/dhcplb/lib/lpm"
	"github.com/stretchr/testify/require"
)

// The static file path stores an lpm.Trie directly in Config.SubnetOverrides, so
// the trie must keep satisfying the interface.
var _ SubnetOverrideSource = (*lpm.Trie[SubnetOverride])(nil)

// isNilSource performs the same nil check handleSubnetOverride does. It exists as
// a function so the comparison happens on an interface value whose dynamic type
// is not known at the call site.
func isNilSource(src SubnetOverrideSource) bool { return src == nil }

func TestNilTrieBehavesAsEmptySource(t *testing.T) {
	// A nil *lpm.Trie held in a SubnetOverrideSource is a non-nil interface
	// value, so handleSubnetOverride's nil check cannot catch it. It must read
	// as empty rather than panicking.
	var src SubnetOverrideSource = (*lpm.Trie[SubnetOverride])(nil)

	// Checked through a helper rather than inline: require.NotNil unwraps typed
	// nils by reflection, and an inline comparison is statically known to be
	// true. The helper performs exactly the comparison the handler's guard does,
	// on a value the compiler cannot fold away.
	require.False(t, isNilSource(src),
		"a typed nil in an interface is not a nil interface")
	require.Equal(t, 0, src.Len())

	_, ok := src.MatchAll(net.ParseIP("10.0.0.1"), func(SubnetOverride) bool { return true })
	require.False(t, ok)
}

func TestPopulatedTrieAsSource(t *testing.T) {
	trie, err := lpm.New[SubnetOverride](32)
	require.NoError(t, err)

	_, network, err := net.ParseCIDR("10.1.2.0/24")
	require.NoError(t, err)
	require.NoError(t, trie.Insert(network, SubnetOverride{
		Network:  network,
		Override: Override{Host: "10.0.0.2"},
	}))

	var src SubnetOverrideSource = trie
	require.Equal(t, 1, src.Len())

	got, ok := src.MatchAll(net.ParseIP("10.1.2.99"), func(SubnetOverride) bool { return true })
	require.True(t, ok)
	require.Equal(t, "10.0.0.2", got.Override.Host)

	_, ok = src.MatchAll(net.ParseIP("192.0.2.1"), func(SubnetOverride) bool { return true })
	require.False(t, ok)
}
