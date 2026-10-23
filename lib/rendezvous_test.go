/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"encoding/binary"
	"math/rand"
	"net"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func threeBackends() []*DHCPServer {
	return []*DHCPServer{
		testBackend("10.0.0.1", 67), testBackend("10.0.0.2", 67), testBackend("10.0.0.3", 67),
	}
}

// xidsFor returns n reproducible 4-byte transaction IDs.
func xidsFor(n int) [][]byte {
	r := rand.New(rand.NewSource(1))
	out := make([][]byte, n)
	for i := range out {
		out[i] = make([]byte, 4)
		binary.BigEndian.PutUint32(out[i], r.Uint32())
	}
	return out
}

func pick(t *testing.T, r *rendezvous, list []*DHCPServer, msg *DHCPMessage) *DHCPServer {
	t.Helper()
	s, err := r.SelectServerFromList(list, msg)
	require.NoError(t, err)
	return s
}

func withState(b *BackendState) *rendezvous {
	r := new(rendezvous)
	r.attach(b, nil)
	return r
}

func withMetrics() (*rendezvous, *SelectionMetrics) {
	m := NewSelectionMetrics(prometheus.NewRegistry(), "relay1", 4)
	r := new(rendezvous)
	r.attach(nil, m)
	return r, m
}

// Pinned against an independent Python implementation of the same score. A
// change here means relays on different builds disagree mid-upgrade.
func TestRendezvousGoldenPicks(t *testing.T) {
	assert.Equal(t, uint64(0x410767ad655d2ed3), hrwScore([]byte{1, 2, 3, 4}, "10.0.0.3:67"))
	for _, c := range []struct {
		xid  []byte
		want string
	}{
		{[]byte{0x01, 0x02, 0x03, 0x04}, "10.0.0.3"},
		{[]byte{0xde, 0xad, 0xbe, 0xef}, "10.0.0.1"},
		{[]byte{0x00, 0x00, 0x00, 0x03}, "10.0.0.2"},
	} {
		got := pick(t, new(rendezvous), threeBackends(), &DHCPMessage{XID: c.xid})
		assert.Equal(t, c.want, got.Address.String(), "xid %x", c.xid)
	}
}

// Separate instances fed the same servers in a different order must agree:
// that is what makes rebuilds, restarts and relays behind the VIP consistent.
func TestRendezvousIgnoresListOrderAndInstance(t *testing.T) {
	list := threeBackends()
	reversed := []*DHCPServer{list[2], list[1], list[0]}
	for _, xid := range xidsFor(1000) {
		a := pick(t, new(rendezvous), list, &DHCPMessage{XID: xid})
		b := pick(t, new(rendezvous), reversed, &DHCPMessage{XID: xid})
		assert.Equal(t, a.Address.String(), b.Address.String())
	}
}

func TestRendezvousSpreadsEvenly(t *testing.T) {
	list := append(threeBackends(), testBackend("10.0.0.4", 67))
	counts := map[string]int{}
	for _, xid := range xidsFor(40000) {
		counts[pick(t, new(rendezvous), list, &DHCPMessage{XID: xid}).Address.String()]++
	}
	assert.Len(t, counts, 4)
	for ip, n := range counts {
		assert.InDelta(t, 10000, n, 500, "backend %s got %d of 40000", ip, n)
	}
}

// Removing one backend must move only the transactions it held.
func TestRendezvousRemovalMovesOnlyItsShare(t *testing.T) {
	list := append(threeBackends(), testBackend("10.0.0.4", 67), testBackend("10.0.0.5", 67))
	gone := list[2]
	without := []*DHCPServer{list[0], list[1], list[3], list[4]}
	r := new(rendezvous)
	for _, xid := range xidsFor(10000) {
		before := pick(t, r, list, &DHCPMessage{XID: xid})
		after := pick(t, r, without, &DHCPMessage{XID: xid})
		if before != gone {
			assert.Same(t, before, after, "xid %x moved although its backend stayed", xid)
		}
	}
}

func TestRendezvousSkipsDownBackend(t *testing.T) {
	list := threeBackends()
	state := NewBackendState()
	markDown(state, list[1])
	up, withDown := new(rendezvous), withState(state)
	for _, xid := range xidsFor(10000) {
		before := pick(t, up, list, &DHCPMessage{XID: xid})
		after := pick(t, withDown, list, &DHCPMessage{XID: xid})
		assert.NotSame(t, list[1], after)
		if before != list[1] {
			assert.Same(t, before, after)
		}
	}
}

func TestRendezvousFailsOpenWhenAllDown(t *testing.T) {
	list := threeBackends()
	state := NewBackendState()
	for _, s := range list {
		markDown(state, s)
	}
	withDown := withState(state)
	for _, xid := range xidsFor(100) {
		want := pick(t, new(rendezvous), list, &DHCPMessage{XID: xid})
		assert.Same(t, want, pick(t, withDown, list, &DHCPMessage{XID: xid}))
	}
}

func TestRendezvousNamedBackendWins(t *testing.T) {
	list := threeBackends()
	r, m := withMetrics()
	for _, xid := range xidsFor(100) {
		got := pick(t, r, list, &DHCPMessage{XID: xid, ServerID: net.IPv4(10, 0, 0, 2).To4()})
		assert.Same(t, list[1], got)
	}
	assert.Equal(t, 100.0, testutil.ToFloat64(m.serverID.WithLabelValues(serverIDNamed)))
}

func TestRendezvousNamedMatchesAcrossIPForms(t *testing.T) {
	list := threeBackends() // net.ParseIP: the 16-byte form
	four := pick(t, new(rendezvous), list, &DHCPMessage{XID: []byte{9, 9, 9, 9}, ServerID: net.IP{10, 0, 0, 2}})
	sixteen := pick(t, new(rendezvous), list, &DHCPMessage{XID: []byte{9, 9, 9, 9}, ServerID: net.ParseIP("::ffff:10.0.0.2")})
	assert.Same(t, list[1], four)
	assert.Same(t, list[1], sixteen)
}

func TestRendezvousNamedButDownIsHashed(t *testing.T) {
	list := threeBackends()
	state := NewBackendState()
	markDown(state, list[1])
	r, m := withMetrics()
	r.attach(state, m)
	for _, xid := range xidsFor(100) {
		got := pick(t, r, list, &DHCPMessage{XID: xid, ServerID: net.IPv4(10, 0, 0, 2)})
		assert.NotSame(t, list[1], got)
	}
	assert.Equal(t, 100.0, testutil.ToFloat64(m.serverID.WithLabelValues(serverIDDown)))
}

func TestRendezvousUnknownServerIDIsHashed(t *testing.T) {
	list := threeBackends()
	r, m := withMetrics()
	for _, xid := range xidsFor(100) {
		want := pick(t, new(rendezvous), list, &DHCPMessage{XID: xid})
		got := pick(t, r, list, &DHCPMessage{XID: xid, ServerID: net.IPv4(192, 0, 2, 1)})
		assert.Same(t, want, got)
	}
	assert.Equal(t, 100.0, testutil.ToFloat64(m.serverID.WithLabelValues(serverIDUnknown)))
}

func TestRendezvousNoServerIDIsNotCounted(t *testing.T) {
	r, m := withMetrics()
	pick(t, r, threeBackends(), &DHCPMessage{XID: []byte{1, 2, 3, 4}})
	assert.Equal(t, 0, testutil.CollectAndCount(m.serverID))
}

func TestRendezvousNamedSharedIP(t *testing.T) {
	a, b := testBackend("10.0.0.2", 67), testBackend("10.0.0.2", 6767)
	list := []*DHCPServer{testBackend("10.0.0.1", 67), a, b}
	for _, xid := range xidsFor(200) {
		got := pick(t, new(rendezvous), list, &DHCPMessage{XID: xid, ServerID: net.IPv4(10, 0, 0, 2)})
		assert.True(t, got == a || got == b, "picked %s", got)
	}
}

func TestRendezvousRCCohort(t *testing.T) {
	stable := []*DHCPServer{testBackend("10.0.0.1", 67)}
	rc := []*DHCPServer{testBackend("10.0.1.1", 67)}
	r := new(rendezvous)
	require.NoError(t, r.UpdateStableServerList(stable))
	require.NoError(t, r.UpdateRCServerList(rc))

	msg := &DHCPMessage{XID: []byte{1, 2, 3, 4}, ClientID: []byte{2, 0, 0, 0, 0, 1}}
	r.SetRCRatio(0)
	got, err := r.SelectRatioBasedDhcpServer(msg)
	require.NoError(t, err)
	assert.Same(t, stable[0], got)

	r.SetRCRatio(100)
	got, err = r.SelectRatioBasedDhcpServer(msg)
	require.NoError(t, err)
	assert.Same(t, rc[0], got)
}

func TestRendezvousEmptyListIsAnError(t *testing.T) {
	r := new(rendezvous)
	_, err := r.SelectServerFromList(nil, &DHCPMessage{XID: []byte{1, 2, 3, 4}})
	require.Error(t, err)

	// RC branch: rc_ratio above 0 with an empty RC pool, as with xid.
	require.NoError(t, r.UpdateStableServerList(threeBackends()))
	r.SetRCRatio(100)
	_, err = r.SelectRatioBasedDhcpServer(&DHCPMessage{XID: []byte{1, 2, 3, 4}, ClientID: []byte{1}})
	require.Error(t, err)
}

func TestRendezvousLoadsForV4(t *testing.T) {
	algo, err := (&configSpec{Version: 4, AlgorithmName: "rendezvous"}).algorithm(&fakeProvider{})
	require.NoError(t, err)
	assert.Equal(t, rendezvousName, algo.Name())
}

func TestRendezvousRefusedForV6(t *testing.T) {
	_, err := (&configSpec{Version: 6, AlgorithmName: "rendezvous"}).algorithm(&fakeProvider{})
	require.ErrorContains(t, err, "DHCPv4-only")
}

func stableAllDown(t *testing.T, stable, rc AllDownPolicy) (*rendezvous, *SelectionMetrics, []*DHCPServer) {
	t.Helper()
	list := threeBackends()
	state := NewBackendState()
	for _, s := range list {
		markDown(state, s)
	}
	m := NewSelectionMetrics(prometheus.NewRegistry(), "relay1", 4)
	r := new(rendezvous)
	r.attach(state, m)
	r.setAllDown(stable, rc)
	require.NoError(t, r.UpdateStableServerList(list))
	return r, m, list
}

func TestRendezvousStableClosedDrops(t *testing.T) {
	r, m, _ := stableAllDown(t, AllDownClosed, AllDownOpen)
	_, err := r.SelectRatioBasedDhcpServer(&DHCPMessage{XID: []byte{1, 2, 3, 4}, ClientID: []byte{1}})
	require.ErrorIs(t, err, errAllDown)
	assert.Equal(t, 1.0, testutil.ToFloat64(m.allDown.WithLabelValues("pool", "stable", "closed")))
}

func TestRendezvousStableClosedDropsNamed(t *testing.T) {
	r, _, _ := stableAllDown(t, AllDownClosed, AllDownOpen)
	_, err := r.SelectRatioBasedDhcpServer(&DHCPMessage{
		XID: []byte{1, 2, 3, 4}, ClientID: []byte{1}, ServerID: net.IPv4(10, 0, 0, 2),
	})
	require.ErrorIs(t, err, errAllDown)
}

func TestRendezvousStableOpenPicksAndCounts(t *testing.T) {
	r, m, list := stableAllDown(t, AllDownOpen, AllDownOpen)
	got, err := r.SelectRatioBasedDhcpServer(&DHCPMessage{XID: []byte{1, 2, 3, 4}, ClientID: []byte{1}})
	require.NoError(t, err)
	assert.Contains(t, list, got)
	assert.Equal(t, 1.0, testutil.ToFloat64(m.allDown.WithLabelValues("pool", "stable", "open")))
}

func TestRendezvousRCClosedDrops(t *testing.T) {
	r, m, list := stableAllDown(t, AllDownOpen, AllDownClosed)
	require.NoError(t, r.UpdateRCServerList(list))
	r.SetRCRatio(100)
	_, err := r.SelectRatioBasedDhcpServer(&DHCPMessage{XID: []byte{1, 2, 3, 4}, ClientID: []byte{1}})
	require.ErrorIs(t, err, errAllDown)
	assert.Equal(t, 1.0, testutil.ToFloat64(m.allDown.WithLabelValues("pool", "rc", "closed")))
}

func TestRendezvousStableNotAllDownIgnoresPolicy(t *testing.T) {
	list := threeBackends()
	state := NewBackendState()
	markDown(state, list[0])
	m := NewSelectionMetrics(prometheus.NewRegistry(), "relay1", 4)
	r := new(rendezvous)
	r.attach(state, m)
	r.setAllDown(AllDownClosed, AllDownClosed)
	require.NoError(t, r.UpdateStableServerList(list))
	_, err := r.SelectRatioBasedDhcpServer(&DHCPMessage{XID: []byte{1, 2, 3, 4}, ClientID: []byte{1}})
	require.NoError(t, err)
	assert.Equal(t, 0, testutil.CollectAndCount(m.allDown))
}

func TestAllDownConfigKeys(t *testing.T) {
	algo, err := (&configSpec{Version: 4, AlgorithmName: "rendezvous", StableAllDown: "closed"}).algorithm(&fakeProvider{})
	require.NoError(t, err)
	assert.Equal(t, AllDownClosed, algo.(*rendezvous).stableAllDown)
	assert.Equal(t, AllDownOpen, algo.(*rendezvous).rcAllDown)

	_, err = (&configSpec{Version: 4, AlgorithmName: "rendezvous", RCAllDown: "fallthrough"}).algorithm(&fakeProvider{})
	require.ErrorContains(t, err, "tiers only")
	_, err = (&configSpec{Version: 4, AlgorithmName: "rendezvous", StableAllDown: "nope"}).algorithm(&fakeProvider{})
	require.ErrorContains(t, err, "nope")
	_, err = (&configSpec{Version: 4, AlgorithmName: "xid", StableAllDown: "closed"}).algorithm(&fakeProvider{})
	require.ErrorContains(t, err, "rendezvous")
	_, err = (&configSpec{Version: 4, AlgorithmName: "xid", StableAllDown: "open"}).algorithm(&fakeProvider{})
	require.NoError(t, err, "open is the default and fine with any algorithm")
}
