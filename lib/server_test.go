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

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/dhcpv6"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testConfig(addrs ...*net.UDPAddr) *Config {
	return &Config{Version: 4, Addrs: addrs, Algorithm: new(modulo), PacketBufSize: 1500,
		CacheSize: 16, CacheRate: 16, Rate: 16}
}

func TestNewServerBindsEveryAddress(t *testing.T) {
	s, err := NewServer(context.Background(), testConfig(udp("127.0.0.1:0"), udp("127.0.0.2:0")), false, nil, nil)
	require.NoError(t, err)
	defer s.closeListeners()
	require.Len(t, s.conns, 2)
	assert.Equal(t, "127.0.0.1", s.conns[0].LocalAddr().(*net.UDPAddr).IP.String())
	assert.Equal(t, "127.0.0.2", s.conns[1].LocalAddr().(*net.UDPAddr).IP.String())
}

func TestNewServerBindsAbsentVIP(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewListenerMetrics(reg, "r", 4)
	s, err := NewServer(context.Background(), testConfig(udp("192.0.2.67:0")), false, nil, m)
	require.NoError(t, err)
	defer s.closeListeners()
	require.Len(t, s.conns, 1)
	assert.Equal(t, 1.0, testutil.ToFloat64(m.addresses))
}

func TestNewServerEmptyListBindsNothing(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewListenerMetrics(reg, "r", 4)
	s, err := NewServer(context.Background(), testConfig(), false, nil, m)
	require.NoError(t, err)
	assert.Empty(t, s.conns)
	assert.Equal(t, 0.0, testutil.ToFloat64(m.addresses))
}

func TestNewServerClosesOnPartialBindFailure(t *testing.T) {
	taken, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = taken.Close() }()

	// The first address binds a FIXED port so the test can prove it was
	// released: rebinding it only succeeds if NewServer closed it.
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 3)})
	require.NoError(t, err)
	free := probe.LocalAddr().(*net.UDPAddr)
	require.NoError(t, probe.Close())

	_, err = NewServer(context.Background(), testConfig(free, taken.LocalAddr().(*net.UDPAddr)), false, nil, nil)
	require.ErrorContains(t, err, taken.LocalAddr().String())
	require.True(t, errors.Is(err, syscall.EADDRINUSE), "got %v", err)

	again, err := net.ListenUDP("udp4", free)
	require.NoError(t, err, "the socket opened before the failure was not closed")
	_ = again.Close()
}

func TestEmptyListenAndServeReturnsWhenContextEnds(t *testing.T) {
	s, err := NewServer(context.Background(), testConfig(), true, nil, nil)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, s.ListenAndServe(ctx), context.DeadlineExceeded)
}

func TestSetConfigFlagsAChangedListenSet(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewListenerMetrics(reg, "r", 4)
	s, err := NewServer(context.Background(), testConfig(udp("127.0.0.1:0")), true, nil, m)
	require.NoError(t, err)
	defer s.closeListeners()
	// Compare against what was CONFIGURED, not the kernel-chosen port.
	configured := s.bound[0]

	s.SetConfig(testConfig(configured, udp("192.0.2.9:67")))
	assert.Equal(t, 1.0, testutil.ToFloat64(m.stale))
	s.SetConfig(testConfig(configured))
	assert.Equal(t, 0.0, testutil.ToFloat64(m.stale))
}

// A reader whose socket has been closed must stop, not spin: the serve loop
// ends on net.ErrClosed. Spinning here once flooded a test run with 17920
// "use of closed network connection" errors and starved a timing-sensitive
// test.
func TestHandleConnectionReportsClosedSocket(t *testing.T) {
	s, err := NewServer(context.Background(), testConfig(udp("127.0.0.1:0")), true, nil, nil)
	require.NoError(t, err)
	conn := s.conns[0]
	s.closeListeners()
	require.ErrorIs(t, s.handleConnection(context.Background(), conn), net.ErrClosed)
}

func TestServeLoopStopsWhenItsSocketCloses(t *testing.T) {
	s, err := NewServer(context.Background(), testConfig(udp("127.0.0.1:0")), true, nil, nil)
	require.NoError(t, err)
	conn := s.conns[0] // taken before closeListeners clears the slice
	done := make(chan struct{})
	go func() {
		s.serve(context.Background(), conn)
		close(done)
	}()
	s.closeListeners()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the serve loop kept running after its socket was closed")
	}
}

// echoHandler answers every v4 packet with itself, so server mode replies
// without any backend.
type echoHandler struct{}

func (echoHandler) ServeDHCPv4(_ context.Context, p *dhcpv4.DHCPv4) (*dhcpv4.DHCPv4, error) {
	return p, nil
}

func (echoHandler) ServeDHCPv6(_ context.Context, p dhcpv6.DHCPv6) (dhcpv6.DHCPv6, error) {
	return p, nil
}

// A reply leaves from the listen socket the request ARRIVED on -- so behind
// anycast it comes from the VIP the relay used, not from whichever socket was
// bound first. Server mode sends the reply to giaddr:67, so the "relay" here
// binds 67 on its own loopback address (the test container runs as root).
func TestReplyLeavesFromTheArrivingSocket(t *testing.T) {
	relay, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 4), Port: dhcpv4.ServerPort})
	if err != nil {
		t.Skipf("cannot bind the relay's port 67 here: %v", err)
	}
	defer func() { _ = relay.Close() }()

	cfg := testConfig(udp("127.0.0.2:0"), udp("127.0.0.3:0"))
	cfg.Handler = echoHandler{}
	s, err := NewServer(context.Background(), cfg, true, nil, nil)
	require.NoError(t, err)
	defer s.closeListeners()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.ListenAndServe(ctx) }()

	for _, target := range s.conns {
		req, err := dhcpv4.NewDiscovery(net.HardwareAddr{2, 0, 0, 0, 0, 1})
		require.NoError(t, err)
		req.GatewayIPAddr = net.IPv4(127, 0, 0, 4)
		_, err = relay.WriteToUDP(req.ToBytes(), target.LocalAddr().(*net.UDPAddr))
		require.NoError(t, err)

		buf := make([]byte, 1500)
		require.NoError(t, relay.SetReadDeadline(time.Now().Add(2*time.Second)))
		_, from, err := relay.ReadFromUDP(buf)
		require.NoError(t, err)
		assert.Equal(t, target.LocalAddr().String(), from.String())
	}
}

func listenBackend(t *testing.T, ip string) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(ip)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func backendFor(c *net.UDPConn) *DHCPServer {
	a := c.LocalAddr().(*net.UDPAddr)
	return NewDHCPServer(a.IP.String(), a.IP, a.Port)
}

func readV4(t *testing.T, c *net.UDPConn, wait time.Duration) (*dhcpv4.DHCPv4, error) {
	t.Helper()
	buf := make([]byte, 1500)
	require.NoError(t, c.SetReadDeadline(time.Now().Add(wait)))
	n, _, err := c.ReadFromUDP(buf)
	if err != nil {
		return nil, err
	}
	return dhcpv4.FromBytes(buf[:n])
}

// fanOutServer is a relay whose MAC override sends to a fan-out tier of a and b.
func fanOutServer(t *testing.T, a, b *net.UDPConn, mac net.HardwareAddr, rate int) *Server {
	t.Helper()
	cfg := testConfig(udp("127.0.0.2:0"))
	cfg.Rate = rate
	cfg.HostSourcer = &fakeTierSourcer{tiers: map[string]TierInfo{
		"fan": {Servers: []*DHCPServer{backendFor(a), backendFor(b)}, FanOut: true},
	}}
	cfg.Overrides = map[string]Override{mac.String(): {Tier: "fan"}}
	s, err := NewServer(context.Background(), cfg, false, nil, nil)
	require.NoError(t, err)
	t.Cleanup(s.closeListeners)
	return s
}

func discoverFrom(t *testing.T, mac net.HardwareAddr) *dhcpv4.DHCPv4 {
	t.Helper()
	req, err := dhcpv4.NewDiscovery(mac)
	require.NoError(t, err)
	req.GatewayIPAddr = net.IPv4(192, 0, 2, 1)
	return req
}

func TestRelayFansOutToEveryMember(t *testing.T) {
	a, b := listenBackend(t, "127.0.0.5"), listenBackend(t, "127.0.0.6")
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 0x10}
	s := fanOutServer(t, a, b, mac, 16)
	req := discoverFrom(t, mac)
	s.handleRawPacketV4(context.Background(), s.conns[0], req.ToBytes(), udp("192.0.2.1:67"))

	for _, c := range []*net.UDPConn{a, b} {
		got, err := readV4(t, c, 2*time.Second)
		require.NoError(t, err)
		assert.Equal(t, req.TransactionID, got.TransactionID)
		assert.Equal(t, uint8(1), got.HopCount, "hop count is incremented once, not per destination")
	}
}

// Each destination is throttled by its own address: one member over its rate
// must not stop the send to the other.
func TestRelayFanOutSurvivesThrottledMember(t *testing.T) {
	a, b := listenBackend(t, "127.0.0.5"), listenBackend(t, "127.0.0.6")
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 0x11}
	s := fanOutServer(t, a, b, mac, 1)
	ok, _ := s.throttle.OK(backendFor(a).Address.String()) // spends a's only token
	require.True(t, ok)

	req := discoverFrom(t, mac)
	s.handleRawPacketV4(context.Background(), s.conns[0], req.ToBytes(), udp("192.0.2.1:67"))

	got, err := readV4(t, b, 2*time.Second)
	require.NoError(t, err)
	assert.Equal(t, req.TransactionID, got.TransactionID)
	_, err = readV4(t, a, 200*time.Millisecond)
	assert.Error(t, err, "the throttled member should not have received the packet")
}

// Start and every reload must hand the config's backend state to the algorithm;
// a reload builds a new algorithm, and main attaches the same state to every
// config, so a down mark survives the reload.
func TestServerAttachesBackendStateOnStartAndReload(t *testing.T) {
	state := NewBackendState()
	first := new(rendezvous)
	cfg := testConfig(udp("127.0.0.1:0"))
	cfg.Algorithm = first
	cfg.Backends = state
	cfg.Selection = NewSelectionMetrics(prometheus.NewRegistry(), "r", 4)
	s, err := NewServer(context.Background(), cfg, true, nil, nil)
	require.NoError(t, err)
	defer s.closeListeners()
	assert.Same(t, state, first.backends)
	assert.Same(t, cfg.Selection, first.metrics)

	dead := testBackend("10.0.0.9", 67)
	markDown(state, dead)

	second := new(rendezvous)
	next := testConfig(s.bound[0])
	next.Algorithm = second
	next.Backends = state
	s.SetConfig(next)
	assert.Same(t, state, second.backends)
	assert.False(t, second.backends.Up(dead))
}

// End to end through the relay path: a REQUEST naming backend B reaches B for
// every transaction, and never the other backend.
func TestRelayRoutesRequestToTheNamedBackend(t *testing.T) {
	a, b := listenBackend(t, "127.0.0.5"), listenBackend(t, "127.0.0.6")
	algo := new(rendezvous)
	cfg := testConfig(udp("127.0.0.2:0"))
	cfg.Algorithm = algo
	s, err := NewServer(context.Background(), cfg, false, nil, nil)
	require.NoError(t, err)
	defer s.closeListeners()
	require.NoError(t, algo.UpdateStableServerList([]*DHCPServer{backendFor(a), backendFor(b)}))

	for i := 0; i < 8; i++ {
		req, err := dhcpv4.NewDiscovery(net.HardwareAddr{2, 0, 0, 0, 0, byte(i)})
		require.NoError(t, err)
		req.UpdateOption(dhcpv4.OptMessageType(dhcpv4.MessageTypeRequest))
		req.UpdateOption(dhcpv4.OptServerIdentifier(net.IPv4(127, 0, 0, 6)))
		req.GatewayIPAddr = net.IPv4(192, 0, 2, 1)
		s.handleRawPacketV4(context.Background(), s.conns[0], req.ToBytes(), udp("192.0.2.1:67"))

		got, err := readV4(t, b, 2*time.Second)
		require.NoError(t, err)
		assert.Equal(t, req.TransactionID, got.TransactionID)
	}
	_, err = readV4(t, a, 200*time.Millisecond)
	assert.Error(t, err, "backend A received a packet naming B")
}
