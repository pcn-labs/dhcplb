/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseAllDownPolicy(t *testing.T) {
	for in, want := range map[string]AllDownPolicy{
		"": AllDownOpen, "open": AllDownOpen, "closed": AllDownClosed, "fallthrough": AllDownFallThrough,
	} {
		got, err := ParseAllDownPolicy(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	_, err := ParseAllDownPolicy("sideways")
	require.ErrorContains(t, err, "sideways")
}

func TestBackendStateAllDown(t *testing.T) {
	list := threeBackends()
	var none *BackendState
	assert.False(t, none.allDown(list))
	b := NewBackendState()
	assert.False(t, b.allDown(nil))
	markDown(b, list[0])
	markDown(b, list[1])
	assert.False(t, b.allDown(list), "one still up")
	markDown(b, list[2])
	assert.True(t, b.allDown(list))
}
