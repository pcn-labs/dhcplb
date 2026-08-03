/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/meta/dhcplb/lib/lpm"
)

// subnetOrder drains the trie's match order for a given gateway address.
func subnetOrder(tr *lpm.Trie[SubnetOverride], ip string) []string {
	var got []string
	tr.MatchAll(net.ParseIP(ip), func(so SubnetOverride) bool {
		got = append(got, so.Network.String())
		return false
	})
	return got
}

func TestParseOverridesLongestPrefixFirst(t *testing.T) {
	j := []byte(`{
		"v4_subnets": [
			{"subnet": "10.0.0.0/8", "tier": "broad"},
			{"subnet": "10.1.2.0/25", "host": "10.0.0.3"},
			{"subnet": "192.168.1.0/24", "host": "10.0.0.2"}
		]
	}`)
	_, subnets, err := parseOverrides(j, 4)
	if err != nil {
		t.Fatalf("parseOverrides returned error: %s", err)
	}
	if subnets.Len() != 3 {
		t.Fatalf("expected 3 subnet overrides, got %d", subnets.Len())
	}
	got := subnetOrder(subnets, "10.1.2.5")
	want := []string{"10.1.2.0/25", "10.0.0.0/8"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("match order for 10.1.2.5 = %v, want %v", got, want)
	}
}

// Duplicate CIDRs are rejected rather than silently resolved: two rules of
// identical specificity have no non-arbitrary winner, and duplicates are the
// only input that makes lookup linear in rule count.
func TestParseOverridesRejectsDuplicateSubnet(t *testing.T) {
	j := []byte(`{
		"v4_subnets": [
			{"subnet": "192.168.1.0/24", "host": "10.0.0.1"},
			{"subnet": "192.168.1.0/24", "host": "10.0.0.2"}
		]
	}`)
	_, _, err := parseOverrides(j, 4)
	if err == nil {
		t.Fatal("expected an error for a duplicate subnet, got nil")
	}
	// The message must name the offending CIDR so the config is fixable.
	if !strings.Contains(err.Error(), "192.168.1.0/24") {
		t.Errorf("error %q does not name the duplicated subnet", err)
	}
}

// Detection is on the masked prefix, so host bits do not disguise a duplicate.
func TestParseOverridesRejectsDuplicateSubnetAfterMasking(t *testing.T) {
	j := []byte(`{
		"v4_subnets": [
			{"subnet": "192.168.1.0/24", "host": "10.0.0.1"},
			{"subnet": "192.168.1.99/24", "host": "10.0.0.2"}
		]
	}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Fatal("expected an error for a duplicate subnet differing only in host bits, got nil")
	}
}

func TestParseOverridesRejectsWrongFamilySubnet(t *testing.T) {
	// A v6 CIDR under v4_subnets used to parse fine, sort to the front as a /32,
	// and then never match anything — a silently dead top-priority rule.
	j := []byte(`{"v4_subnets": [{"subnet": "2001:db8::/32", "host": "10.0.0.1"}]}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Error("expected an error for a v6 subnet in v4_subnets, got nil")
	}
	j = []byte(`{"v6_subnets": [{"subnet": "10.0.0.0/8", "host": "2001:db8::1"}]}`)
	if _, _, err := parseOverrides(j, 6); err == nil {
		t.Error("expected an error for a v4 subnet in v6_subnets, got nil")
	}
}

func TestParseOverridesVersionSelection(t *testing.T) {
	j := []byte(`{
		"v4": {"12:34:56:78:90:ab": {"host": "10.0.0.1"}},
		"v4_subnets": [{"subnet": "10.0.0.0/8", "host": "10.0.0.2"}],
		"v6": {"de:ad:be:ef:00:01": {"host": "2001:db8::1"}},
		"v6_subnets": [{"subnet": "2001:db8::/32", "host": "2001:db8::2"}]
	}`)

	macV4, subV4, err := parseOverrides(j, 4)
	if err != nil {
		t.Fatalf("v4 parseOverrides error: %s", err)
	}
	if _, ok := macV4["12:34:56:78:90:ab"]; !ok {
		t.Errorf("v4 MAC override missing")
	}
	if subV4.Len() != 1 {
		t.Errorf("expected 1 v4 subnet, got %d", subV4.Len())
	}

	macV6, subV6, err := parseOverrides(j, 6)
	if err != nil {
		t.Fatalf("v6 parseOverrides error: %s", err)
	}
	if _, ok := macV6["de:ad:be:ef:00:01"]; !ok {
		t.Errorf("v6 MAC override missing")
	}
	if subV6.Len() != 1 {
		t.Errorf("expected 1 v6 subnet, got %d", subV6.Len())
	}
}

func TestParseOverridesInvalidCIDR(t *testing.T) {
	j := []byte(`{"v4_subnets": [{"subnet": "not-a-subnet", "host": "10.0.0.1"}]}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Fatal("expected error for invalid CIDR, got nil")
	}
}

func TestParseOverridesRejectsSubnetWithoutHostOrTier(t *testing.T) {
	j := []byte(`{"v4_subnets": [{"subnet": "10.0.0.0/8"}]}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Fatal("expected error for subnet override with neither host nor tier, got nil")
	}
}

func TestParseOverridesRejectsMacWithoutHostOrTier(t *testing.T) {
	j := []byte(`{"v4": {"12:34:56:78:90:ab": {}}}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Fatal("expected error for MAC override with neither host nor tier, got nil")
	}
}

func TestParseOverridesRejectsBadHostIP(t *testing.T) {
	j := []byte(`{"v4_subnets": [{"subnet": "10.0.0.0/8", "host": "10.0.0.300"}]}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Fatal("expected error for unparseable host IP, got nil")
	}
}

func TestParseOverridesNormalisesMacKeys(t *testing.T) {
	// Lookups use net.HardwareAddr.String(), which is lowercase and
	// colon-separated. Any accepted spelling must normalise to that form.
	for _, spelling := range []string{
		"12:34:56:78:90:ab",
		"12:34:56:78:90:AB",
		"12-34-56-78-90-ab",
		"12-34-56-78-90-AB",
	} {
		j := []byte(`{"v4": {"` + spelling + `": {"host": "10.0.0.1"}}}`)
		macs, _, err := parseOverrides(j, 4)
		if err != nil {
			t.Fatalf("%s: parseOverrides returned error: %s", spelling, err)
		}
		if _, ok := macs["12:34:56:78:90:ab"]; !ok {
			t.Errorf("%s: normalised key missing; got keys %v", spelling, macs)
		}
	}
}

func TestParseOverridesRejectsUnparseableMac(t *testing.T) {
	j := []byte(`{"v4": {"not-a-mac": {"host": "10.0.0.1"}}}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Error("expected an error for an unparseable MAC key, got nil")
	}
}

func TestParseOverridesRejectsDuplicateMacSpellings(t *testing.T) {
	// Two spellings of one address are ambiguous: silently picking a winner
	// would depend on Go's map iteration order.
	j := []byte(`{"v4": {
		"12:34:56:78:90:ab": {"host": "10.0.0.1"},
		"12-34-56-78-90-AB": {"host": "10.0.0.2"}
	}}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Error("expected an error for duplicate MAC spellings, got nil")
	}
}

func TestParseOverridesRejectsWrongFamilyHost(t *testing.T) {
	j := []byte(`{"v4": {"12:34:56:78:90:ab": {"host": "2001:db8::1"}}}`)
	if _, _, err := parseOverrides(j, 4); err == nil {
		t.Error("expected an error for a v6 host in a v4 config, got nil")
	}
	j = []byte(`{"v6": {"12:34:56:78:90:ab": {"host": "10.0.0.1"}}}`)
	if _, _, err := parseOverrides(j, 6); err == nil {
		t.Error("expected an error for a v4 host in a v6 config, got nil")
	}
	// The matching family is accepted.
	j = []byte(`{"v6": {"12:34:56:78:90:ab": {"host": "2001:db8::1"}}}`)
	if _, _, err := parseOverrides(j, 6); err != nil {
		t.Errorf("v6 host in a v6 config rejected: %s", err)
	}
}

// fakeProvider is a ConfigProvider supplying no extras, no custom algorithm and
// no handler, so WatchConfig can be exercised against real files on disk.
type fakeProvider struct{}

func (f *fakeProvider) NewHostSourcer(sourcerType, args string, version int) (DHCPServerSourcer, error) {
	return nil, fmt.Errorf("unsupported sourcer %q", sourcerType)
}
func (f *fakeProvider) ParseExtras(json.RawMessage) (interface{}, error) { return nil, nil }
func (f *fakeProvider) NewDHCPBalancingAlgorithm(int) (DHCPBalancingAlgorithm, error) {
	return nil, nil
}
func (f *fakeProvider) NewHandler(interface{}, int) (Handler, error) { return nil, nil }

func TestWatchConfigSurvivesBadReload(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	overridesPath := filepath.Join(dir, "overrides.json")
	hostsPath := filepath.Join(dir, "hosts.txt")

	good := []byte(`{"v4": {"version": 4, "listen_addr": "::", "port": 67,
		"algorithm": "xid", "host_sourcer": "file:` + hostsPath + `",
		"packet_buf_size": 1024, "update_server_interval": 30,
		"throttle_cache_size": 1024, "throttle_cache_rate": 128, "throttle_rate": 1024}}`)
	if err := os.WriteFile(hostsPath, []byte("10.0.0.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overridesPath, []byte(`{"v4": {}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Sanity: the good config must load, else the test proves nothing.
	if _, err := LoadConfig(configPath, overridesPath, 4, &fakeProvider{}); err != nil {
		t.Fatalf("baseline LoadConfig failed: %s", err)
	}

	ch, err := WatchConfig(configPath, overridesPath, 4, &fakeProvider{})
	if err != nil {
		t.Fatalf("WatchConfig: %s", err)
	}

	// An overrides file that fails validation: neither host nor tier. It lands
	// by rename: os.WriteFile truncates first, and a watcher that wakes on the
	// truncate reads an empty file -- which is a valid "no overrides" config and
	// gets published, failing this test under load for a reason it is not about.
	staged := filepath.Join(dir, "overrides.staged")
	if err := os.WriteFile(staged, []byte(`{"v4": {"12:34:56:78:90:ab": {}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staged, overridesPath); err != nil {
		t.Fatal(err)
	}

	select {
	case cfg := <-ch:
		t.Fatalf("a config was published for an invalid overrides file: %+v", cfg)
	case <-time.After(500 * time.Millisecond):
	}
}
