/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// statusSourcer serves fixed pools; it does not list tiers.
type statusSourcer struct {
	stable, rc []*DHCPServer
	err        error
}

func (f *statusSourcer) GetStableServers() ([]*DHCPServer, error) { return f.stable, f.err }
func (f *statusSourcer) GetRCServers() ([]*DHCPServer, error)     { return f.rc, nil }
func (f *statusSourcer) GetServersFromTier(string) ([]*DHCPServer, error) {
	return nil, errors.New("not a tier sourcer")
}

// statusTierSourcer adds a tier listing.
type statusTierSourcer struct {
	statusSourcer
	tiers map[string]TierInfo
}

func (f *statusTierSourcer) ListTiers() (map[string]TierInfo, error) { return f.tiers, nil }

var (
	bA = testBackend("10.0.0.1", 67)
	bB = testBackend("10.0.0.2", 67)
	bC = testBackend("10.0.0.3", 67)
	bD = testBackend("10.0.0.4", 67)
)

func tierSrc(stable, rc []*DHCPServer, tiers map[string]TierInfo) *statusTierSourcer {
	return &statusTierSourcer{statusSourcer: statusSourcer{stable: stable, rc: rc}, tiers: tiers}
}

func markUp(b *BackendState, s *DHCPServer) {
	b.Report(HealthReport{Address: s.Address, Port: s.Port, Up: true, ObservedAt: t0})
}

func TestStatusAllDownWhenEveryMemberDown(t *testing.T) {
	b := NewBackendState()
	for _, s := range []*DHCPServer{bA, bB, bC} {
		markDown(b, s)
	}
	src := tierSrc([]*DHCPServer{bA, bB}, nil, map[string]TierInfo{"t1": {Servers: []*DHCPServer{bC}}})
	st, err := ComputeBackendStatus(4, src, b)
	require.NoError(t, err)
	assert.True(t, st.AllDown)
	assert.Equal(t, 4, st.Family)
	assert.Equal(t, 3, st.Members)
	assert.Equal(t, 3, st.Down)
	assert.Equal(t, []GroupStatus{
		{Kind: "pool", Name: "stable", Members: 2, Down: 2},
		{Kind: "pool", Name: "rc", Members: 0, Down: 0},
		{Kind: "tier", Name: "t1", Members: 1, Down: 1},
	}, st.Groups)
}

func TestStatusOneUpMemberKeepsVIP(t *testing.T) {
	b := NewBackendState()
	markDown(b, bA)
	markDown(b, bB)
	markUp(b, bC)
	src := tierSrc([]*DHCPServer{bA, bB}, nil, map[string]TierInfo{"t1": {Servers: []*DHCPServer{bC}}})
	st, err := ComputeBackendStatus(4, src, b)
	require.NoError(t, err)
	assert.False(t, st.AllDown)
	assert.Equal(t, 2, st.Down)
}

// A backend the health platform never reported on is not health-checked, and
// an unchecked member always counts as up.
func TestStatusUnreportedMemberCountsUp(t *testing.T) {
	b := NewBackendState()
	markDown(b, bA)
	markDown(b, bB)
	src := tierSrc([]*DHCPServer{bA, bB}, nil, map[string]TierInfo{"t1": {Servers: []*DHCPServer{bC}}})
	st, err := ComputeBackendStatus(4, src, b)
	require.NoError(t, err)
	assert.False(t, st.AllDown)
}

func TestStatusOverlappingMemberCountsOnce(t *testing.T) {
	b := NewBackendState()
	markDown(b, bA)
	markUp(b, bB)
	src := tierSrc([]*DHCPServer{bA}, nil, map[string]TierInfo{"t1": {Servers: []*DHCPServer{bA, bB}}})
	st, err := ComputeBackendStatus(4, src, b)
	require.NoError(t, err)
	assert.Equal(t, 2, st.Members)
	assert.Equal(t, 1, st.Down)
	assert.False(t, st.AllDown)
	assert.Equal(t, GroupStatus{Kind: "pool", Name: "stable", Members: 1, Down: 1}, st.Groups[0])

	b.Report(rep("10.0.0.2", 67, false, t0.Add(1)))
	st, err = ComputeBackendStatus(4, src, b)
	require.NoError(t, err)
	assert.True(t, st.AllDown)
	assert.Equal(t, 2, st.Members)
	assert.Equal(t, 2, st.Down)
}

// No members at all is a configuration state, not a health verdict.
func TestStatusNoMembersIsNotAllDown(t *testing.T) {
	st, err := ComputeBackendStatus(4, tierSrc(nil, nil, nil), NewBackendState())
	require.NoError(t, err)
	assert.False(t, st.AllDown)
	assert.Equal(t, 0, st.Members)
}

func TestStatusFanOutTierCounts(t *testing.T) {
	b := NewBackendState()
	markDown(b, bA)
	markUp(b, bD)
	src := tierSrc([]*DHCPServer{bA}, nil, map[string]TierInfo{"f": {Servers: []*DHCPServer{bD}, FanOut: true}})
	st, err := ComputeBackendStatus(4, src, b)
	require.NoError(t, err)
	assert.False(t, st.AllDown)
}

func TestStatusTiersSortedAfterPools(t *testing.T) {
	src := tierSrc(nil, nil, map[string]TierInfo{"zeta": {}, "alpha": {}})
	st, err := ComputeBackendStatus(4, src, NewBackendState())
	require.NoError(t, err)
	names := make([]string, 0, len(st.Groups))
	for _, g := range st.Groups {
		names = append(names, g.Name)
	}
	assert.Equal(t, []string{"stable", "rc", "alpha", "zeta"}, names)
}

func TestStatusWithoutTierListerUsesPoolsOnly(t *testing.T) {
	src := &statusSourcer{stable: []*DHCPServer{bA}, rc: []*DHCPServer{bB}}
	st, err := ComputeBackendStatus(4, src, NewBackendState())
	require.NoError(t, err)
	require.Len(t, st.Groups, 2)
	assert.Equal(t, 2, st.Members)
}

func TestStatusSourcerErrorIsReturned(t *testing.T) {
	src := &statusSourcer{err: errors.New("no snapshot")}
	_, err := ComputeBackendStatus(4, src, NewBackendState())
	assert.Error(t, err)
}

func TestStatusViewErrorsBeforeSet(t *testing.T) {
	_, err := NewStatusView(4, NewBackendState()).Status()
	assert.Error(t, err)
}

func TestStatusViewFollowsSet(t *testing.T) {
	b := NewBackendState()
	markDown(b, bA)
	v := NewStatusView(4, b)

	v.Set(&Config{HostSourcer: &statusSourcer{stable: []*DHCPServer{bA}}})
	st, err := v.Status()
	require.NoError(t, err)
	assert.True(t, st.AllDown)

	v.Set(&Config{HostSourcer: &statusSourcer{stable: []*DHCPServer{bA, bB}}})
	st, err = v.Status()
	require.NoError(t, err)
	assert.False(t, st.AllDown)
	assert.Equal(t, 2, st.Members)
}
