/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"syscall"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sys/unix"
)

// freebindControl marks a socket IP_FREEBIND (v4) or IPV6_FREEBIND (v6) before
// bind(2), so an address that is not on the host yet binds anyway. Behind an
// anycast manager that adds the VIP only once the node is healthy, that is the
// normal state at boot. The socket then receives the moment the address
// appears, stops while it is gone and resumes when it returns -- including
// when its device is deleted and recreated, because nothing ties the socket to
// an interface (measured on a real host, 2026-09-24).
func freebindControl(network, _ string, c syscall.RawConn) error {
	var sockErr error
	if err := c.Control(func(fd uintptr) {
		if network == "udp6" {
			sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_FREEBIND, 1)
			return
		}
		sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_FREEBIND, 1)
	}); err != nil {
		return err
	}
	return sockErr
}

// listenFreebind binds one UDP listen socket with FREEBIND. A missing address
// never fails; anything else (EADDRINUSE, EACCES) is returned as it is.
//
// The network is always "udp", exactly as the pre-FREEBIND code passed to
// net.ListenUDP: a wildcard "::" then stays a DUAL-STACK socket (a legacy
// listen_addr of "::" in a v4 block keeps receiving IPv4), and Go still hands
// freebindControl the resolved "udp4"/"udp6" so it picks the right option.
func listenFreebind(ctx context.Context, addr *net.UDPAddr) (*net.UDPConn, error) {
	lc := net.ListenConfig{Control: freebindControl}
	pc, err := lc.ListenPacket(ctx, "udp", addr.String())
	if err != nil {
		return nil, err
	}
	conn, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return nil, fmt.Errorf("listen %s: unexpected socket type %T", addr, pc)
	}
	return conn, nil
}

// listenKeys is the order-insensitive identity of a listen set: normalised
// ip:port strings, sorted. net.IP.String prints a v4-mapped address as plain
// IPv4, so two spellings of one address compare equal.
func listenKeys(addrs []*net.UDPAddr) []string {
	keys := make([]string, 0, len(addrs))
	for _, a := range addrs {
		keys = append(keys, net.JoinHostPort(a.IP.String(), strconv.Itoa(a.Port)))
	}
	sort.Strings(keys)
	return keys
}

// listenSetDiffers reports whether a reloaded config asks for a different
// listen set than the one bound. Sockets are bound once, so a difference means
// a restart is pending.
func listenSetDiffers(bound, wanted []*net.UDPAddr) bool {
	a, b := listenKeys(bound), listenKeys(wanted)
	if len(a) != len(b) {
		return true
	}
	for i := range a {
		if a[i] != b[i] {
			return true
		}
	}
	return false
}

// ListenerMetrics exposes the bound listen set, so an empty list (no DHCP
// served) and a pending restart are visible from outside the process.
type ListenerMetrics struct {
	addresses prometheus.Gauge
	stale     prometheus.Gauge
}

// NewListenerMetrics registers the listener gauges, labelled with the relay
// identity and address family like the selection counters.
func NewListenerMetrics(reg prometheus.Registerer, relayID string, family int) *ListenerMetrics {
	labels := prometheus.Labels{"relay_id": relayID, "family": strconv.Itoa(family)}
	m := &ListenerMetrics{
		addresses: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dhcplb_listen_addresses",
			Help: "Listen sockets bound. 0 means no listen addresses are " +
				"configured and no DHCP is served.",
			ConstLabels: labels,
		}),
		stale: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "dhcplb_listen_config_stale",
			Help: "1 while the config file's listen addresses differ from the " +
				"bound set: a restart is pending.",
			ConstLabels: labels,
		}),
	}
	if reg != nil {
		reg.MustRegister(m.addresses, m.stale)
	}
	return m
}

// setBound records how many listen sockets are bound. Nil-safe, so a Server
// built without a registry works unchanged.
func (m *ListenerMetrics) setBound(n int) {
	if m == nil {
		return
	}
	m.addresses.Set(float64(n))
}

// setStale records whether a restart is pending. Nil-safe.
func (m *ListenerMetrics) setStale(stale bool) {
	if m == nil {
		return
	}
	v := 0.0
	if stale {
		v = 1
	}
	m.stale.Set(v)
}
