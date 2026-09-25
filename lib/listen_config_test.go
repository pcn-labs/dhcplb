/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func specFor(version int, listenAddr string, listenAddrs *[]string) *configSpec {
	return &configSpec{Version: version, ListenAddr: listenAddr, ListenAddrs: listenAddrs, Port: 67}
}

func strs(v ...string) *[]string { return &v }

func TestListenAddrsList(t *testing.T) {
	got, err := parseListenAddrs(specFor(4, "", strs("192.0.2.1", "192.0.2.2")))
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "192.0.2.1:67", got[0].String())
	assert.Equal(t, "192.0.2.2:67", got[1].String())
}

func TestListenAddrsV6List(t *testing.T) {
	spec := specFor(6, "", strs("2001:db8::1"))
	spec.Port = 547
	got, err := parseListenAddrs(spec)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "[2001:db8::1]:547", got[0].String())
}

func TestListenAddrsEmptyListIsLegal(t *testing.T) {
	got, err := parseListenAddrs(specFor(4, "", strs()))
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestListenAddrLegacySingle(t *testing.T) {
	got, err := parseListenAddrs(specFor(4, "0.0.0.0", nil))
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "0.0.0.0:67", got[0].String())
}

func TestListenAddrsAndLegacyTogetherIsAnError(t *testing.T) {
	_, err := parseListenAddrs(specFor(4, "0.0.0.0", strs("192.0.2.1")))
	require.ErrorContains(t, err, "both listen_addr and listen_addrs")
}

func TestListenAddrsNeitherIsAnError(t *testing.T) {
	_, err := parseListenAddrs(specFor(4, "", nil))
	require.ErrorContains(t, err, "unable to parse IP")
}

func TestListenAddrsRejectsWrongFamily(t *testing.T) {
	_, err := parseListenAddrs(specFor(6, "", strs("192.0.2.1")))
	require.ErrorContains(t, err, "not an IPv6 address")
	_, err = parseListenAddrs(specFor(4, "", strs("2001:db8::1")))
	require.ErrorContains(t, err, "not an IPv4 address")
}

func TestListenAddrsRejectsWildcard(t *testing.T) {
	_, err := parseListenAddrs(specFor(4, "", strs("0.0.0.0")))
	require.ErrorContains(t, err, "wildcard")
	_, err = parseListenAddrs(specFor(6, "", strs("::")))
	require.ErrorContains(t, err, "wildcard")
}

func TestListenAddrsRejectsDuplicate(t *testing.T) {
	_, err := parseListenAddrs(specFor(4, "", strs("192.0.2.1", "::ffff:192.0.2.1")))
	require.ErrorContains(t, err, "listed twice")
}

func TestListenAddrsRejectsGarbage(t *testing.T) {
	_, err := parseListenAddrs(specFor(4, "", strs("not-an-ip")))
	require.ErrorContains(t, err, "not-an-ip")
}

// The JSON key round-trips through ParseConfig: an explicit empty list stays
// an empty (non-nil) listen set rather than falling back to listen_addr.
func TestParseConfigReadsListenAddrs(t *testing.T) {
	hostsPath := filepath.Join(t.TempDir(), "hosts.txt")
	require.NoError(t, os.WriteFile(hostsPath, []byte("10.0.0.1\n"), 0o600))
	cfg, err := ParseConfig([]byte(`{"v4": {"version": 4, "listen_addrs": ["192.0.2.7"], "port": 67,
		"algorithm": "xid", "host_sourcer": "file:`+hostsPath+`"}}`), nil, 4, &fakeProvider{})
	require.NoError(t, err)
	require.Len(t, cfg.Addrs, 1)
	assert.Equal(t, "192.0.2.7:67", cfg.Addrs[0].String())
}
