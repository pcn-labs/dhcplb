/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// writeHosts creates a host list file and returns its path.
func writeHosts(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func TestFileSourcerCloseStopsWatcher(t *testing.T) {
	dir := t.TempDir()
	stable := writeHosts(t, dir, "hosts.txt", "10.0.0.1\n10.0.0.2:6767\n")

	fs, err := NewFileSourcer(stable, "", 4)
	require.NoError(t, err)

	servers, err := fs.GetStableServers()
	require.NoError(t, err)
	require.Len(t, servers, 2)
	require.Equal(t, 67, servers[0].Port, "bare host should take the v4 default port")
	require.Equal(t, 6767, servers[1].Port, "explicit port should be honoured")

	require.NoError(t, fs.Close())
	// Close must be idempotent: superseded configs may be closed more than once
	// and a double close must not panic on an already-closed watcher.
	require.NoError(t, fs.Close())
}

func TestFileSourcerCloseWithRCPath(t *testing.T) {
	dir := t.TempDir()
	stable := writeHosts(t, dir, "stable.txt", "10.0.0.1\n")
	rc := writeHosts(t, dir, "rc.txt", "10.0.0.9\n")

	fs, err := NewFileSourcer(stable, rc, 4)
	require.NoError(t, err)

	rcServers, err := fs.GetRCServers()
	require.NoError(t, err)
	require.Len(t, rcServers, 1)

	require.NoError(t, fs.Close())
}

// The backend status (GET /v1/status and its gauges) reads the pools while the
// fsnotify goroutine rewrites them. Run under -race: an unlocked getter is a
// data race, and a torn slice read in a scrape would crash the relay.
func TestFileSourcerGettersAreSafeDuringReload(t *testing.T) {
	dir := t.TempDir()
	stable := writeHosts(t, dir, "stable.txt", "10.0.0.1\n")
	rc := writeHosts(t, dir, "rc.txt", "10.0.0.9\n")
	fs, err := NewFileSourcer(stable, rc, 4)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fs.Close()) })

	view := NewStatusView(4, NewBackendState())
	view.Set(&Config{HostSourcer: fs})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			_, _ = view.Status()
		}
	}()
	for i := 0; i < 50; i++ {
		require.NoError(t, os.WriteFile(stable, []byte("10.0.0.1\n10.0.0.2\n"), 0o600))
		require.NoError(t, os.WriteFile(rc, []byte("10.0.0.9\n"), 0o600))
	}
	<-done
}

func TestFileSourcerV6DefaultPort(t *testing.T) {
	dir := t.TempDir()
	stable := writeHosts(t, dir, "hosts6.txt", "2001:db8::1\n")

	fs, err := NewFileSourcer(stable, "", 6)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fs.Close()) })

	servers, err := fs.GetStableServers()
	require.NoError(t, err)
	require.Len(t, servers, 1)
	require.Equal(t, 547, servers[0].Port, "bare host should take the v6 default port")
}

func TestAddressForVersion(t *testing.T) {
	tests := []struct {
		name    string
		addrs   []string
		version int
		want    net.IP
	}{
		{"V4SkipsIPv6", []string{"::1", "127.0.0.1"}, 4, net.ParseIP("127.0.0.1")},
		{"V6SkipsIPv4", []string{"127.0.0.1", "::1"}, 6, net.ParseIP("::1")},
		{"V4NoIPv4", []string{"::1"}, 4, nil},
		{"V6NoIPv6", []string{"127.0.0.1"}, 6, nil},
		{"V6SkipsUnparseable", []string{"fe80::1%eth0", "::1"}, 6, net.ParseIP("::1")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, addressForVersion(tt.addrs, tt.version))
		})
	}
}

func TestGetServersFromTierSkipsHostsWithoutAddress(t *testing.T) {
	// LookupHost returns a zoned literal like fe80::1%eth0 unchanged and ParseIP rejects it.
	tests := []struct {
		name    string
		version int
		lines   string
		want    []*DHCPServer
	}{
		{
			name:    "V4Mixed",
			version: 4,
			lines:   "10.0.0.1\nfe80::1%eth0\n10.0.0.2:6767\n",
			want: []*DHCPServer{
				NewDHCPServer("10.0.0.1", net.ParseIP("10.0.0.1"), 67),
				NewDHCPServer("10.0.0.2", net.ParseIP("10.0.0.2"), 6767),
			},
		},
		{
			name:    "V6Mixed",
			version: 6,
			lines:   "2001:db8::1\nfe80::1%eth0\n[2001:db8::2]:5470\n",
			want: []*DHCPServer{
				NewDHCPServer("2001:db8::1", net.ParseIP("2001:db8::1"), 547),
				NewDHCPServer("2001:db8::2", net.ParseIP("2001:db8::2"), 5470),
			},
		},
		{name: "V4NoneUsable", version: 4, lines: "fe80::1%eth0\n"},
		{name: "V6NoneUsable", version: 6, lines: "fe80::1%eth0\n[fe80::2%eth0]:547\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "servers")
			require.NoError(t, os.WriteFile(path, []byte(tt.lines), 0o600))
			fs := &FileSourcer{version: tt.version}
			servers, err := fs.GetServersFromTier(path)
			require.NoError(t, err)
			require.Equal(t, tt.want, servers)
		})
	}
}
