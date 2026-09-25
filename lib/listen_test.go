/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"context"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TEST-NET-1 is never local, so a plain bind fails. This pins the premise the
// whole change rests on: without FREEBIND an absent VIP cannot be bound.
func TestPlainBindToMissingAddressFails(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(192, 0, 2, 53)})
	if err == nil {
		_ = conn.Close()
		t.Skip("192.0.2.53 is local here; cannot exercise the missing-address path")
	}
	require.True(t, errors.Is(err, syscall.EADDRNOTAVAIL), "got %v", err)
}

func TestFreebindBindsMissingIPv4Address(t *testing.T) {
	conn, err := listenFreebind(context.Background(), &net.UDPAddr{IP: net.IPv4(192, 0, 2, 53)})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	assert.Equal(t, "192.0.2.53", conn.LocalAddr().(*net.UDPAddr).IP.String())
}

func TestFreebindBindsMissingIPv6Address(t *testing.T) {
	probe, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Skipf("no IPv6 in this environment: %v", err)
	}
	_ = probe.Close()
	conn, err := listenFreebind(context.Background(), &net.UDPAddr{IP: net.ParseIP("2001:db8::53")})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	assert.Equal(t, "2001:db8::53", conn.LocalAddr().(*net.UDPAddr).IP.String())
}

func TestFreebindStillReportsAddressInUse(t *testing.T) {
	first, err := listenFreebind(context.Background(), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = first.Close() }()
	_, err = listenFreebind(context.Background(), first.LocalAddr().(*net.UDPAddr))
	require.True(t, errors.Is(err, syscall.EADDRINUSE), "got %v", err)
}

func udp(s string) *net.UDPAddr {
	a, err := net.ResolveUDPAddr("udp", s)
	if err != nil {
		panic(err)
	}
	return a
}

func TestListenSetDiffers(t *testing.T) {
	a, b := udp("192.0.2.1:67"), udp("192.0.2.2:67")
	cases := []struct {
		name          string
		bound, wanted []*net.UDPAddr
		differs       bool
	}{
		{"same", []*net.UDPAddr{a, b}, []*net.UDPAddr{a, b}, false},
		{"reordered", []*net.UDPAddr{a, b}, []*net.UDPAddr{b, a}, false},
		{"added", []*net.UDPAddr{a}, []*net.UDPAddr{a, b}, true},
		{"removed", []*net.UDPAddr{a, b}, []*net.UDPAddr{a}, true},
		{"port changed", []*net.UDPAddr{a}, []*net.UDPAddr{udp("192.0.2.1:68")}, true},
		{"both empty", nil, []*net.UDPAddr{}, false},
		{"v4-mapped spelling", []*net.UDPAddr{a}, []*net.UDPAddr{{IP: net.ParseIP("::ffff:192.0.2.1"), Port: 67}}, false},
	}
	for _, c := range cases {
		assert.Equal(t, c.differs, listenSetDiffers(c.bound, c.wanted), c.name)
	}
}

func TestListenerMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewListenerMetrics(reg, "relay-1", 4)
	m.setBound(2)
	m.setStale(true)
	assert.Equal(t, 2.0, testutil.ToFloat64(m.addresses))
	assert.Equal(t, 1.0, testutil.ToFloat64(m.stale))
	m.setStale(false)
	assert.Equal(t, 0.0, testutil.ToFloat64(m.stale))

	var nilMetrics *ListenerMetrics
	nilMetrics.setBound(1) // must not panic: a Server built without a registry
	nilMetrics.setStale(true)
}

// Final-review fix. The pre-FREEBIND code always listened with network "udp",
// so a legacy `listen_addr: "::"` -- even in a v4 block -- was a DUAL-STACK
// socket and received IPv4. Forcing "udp6" made it IPv6-only and would silently
// stop v4 DHCP on such a config. Needs IPv6, so it skips where there is none
// and must be run on a real host.
func TestLegacyWildcardV6ListenerStillReceivesIPv4(t *testing.T) {
	probe, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Skipf("no IPv6 in this environment: %v", err)
	}
	_ = probe.Close()
	conn, err := listenFreebind(context.Background(), &net.UDPAddr{IP: net.IPv6unspecified})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	port := conn.LocalAddr().(*net.UDPAddr).Port

	client, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	_, err = client.Write([]byte("v4"))
	require.NoError(t, err)

	buf := make([]byte, 16)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	n, _, err := conn.ReadFromUDP(buf)
	require.NoError(t, err, "an IPv4 packet did not reach the wildcard [::] listener")
	assert.Equal(t, "v4", string(buf[:n]))
}
