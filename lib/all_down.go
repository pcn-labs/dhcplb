/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"errors"
	"fmt"
)

// AllDownPolicy is what selection does when every member of a pool or tier is
// marked down by the health intake.
type AllDownPolicy string

// The policies. open is the default.
const (
	// AllDownOpen ignores the marks for that group and chooses one member per
	// transaction as if nothing were marked.
	AllDownOpen AllDownPolicy = "open"
	// AllDownClosed drops the packet until a member is marked up.
	AllDownClosed AllDownPolicy = "closed"
	// AllDownFallThrough (tiers only) skips the tier's rule, so selection
	// continues with the next stage.
	AllDownFallThrough AllDownPolicy = "fallthrough"
)

// ParseAllDownPolicy reads a configured policy; empty means open.
func ParseAllDownPolicy(s string) (AllDownPolicy, error) {
	switch p := AllDownPolicy(s); p {
	case "", AllDownOpen:
		return AllDownOpen, nil
	case AllDownClosed, AllDownFallThrough:
		return p, nil
	default:
		return "", fmt.Errorf("all-down policy %q is not open, closed or fallthrough", s)
	}
}

// orOpen maps the zero value -- an unset field, or an older snapshot -- to open.
func (p AllDownPolicy) orOpen() AllDownPolicy {
	if p == "" {
		return AllDownOpen
	}
	return p
}

// errAllDown is why a packet is dropped under the closed policy.
var errAllDown = errors.New("every member is marked down and the all-down policy is closed")

// allDownAware is implemented by algorithms that apply the stable and RC
// all-down policies.
type allDownAware interface {
	setAllDown(stable, rc AllDownPolicy)
}
