/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	dhcplb "github.com/meta/dhcplb/lib"
	"github.com/meta/dhcplb/lib/pgstore"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

// A "pg:" host_sourcer with no store configured must fail loudly. Returning nil
// would let the relay start with no sourcer at all and drop every packet it was
// meant to route.
func TestPGSourcerWithoutStoreIsAnError(t *testing.T) {
	provider := NewDefaultConfigProvider()

	sourcer, err := provider.NewHostSourcer(sourcerTypePG, "", 4)
	require.Error(t, err)
	require.Nil(t, sourcer)
	require.Contains(t, err.Error(), defaultDSNEnv,
		"the error should name the environment variable to set")
}

// Any other sourcer type is the lib package's business, so the provider defers
// without erroring.
func TestUnknownSourcerTypeDefersToLib(t *testing.T) {
	provider := NewDefaultConfigProvider()

	sourcer, err := provider.NewHostSourcer("somethingelse", "args", 4)
	require.NoError(t, err)
	require.Nil(t, sourcer)
}

func TestProviderStubsReturnNothing(t *testing.T) {
	provider := NewDefaultConfigProvider()

	extras, err := provider.ParseExtras(nil)
	require.NoError(t, err)
	require.Nil(t, extras)

	algo, err := provider.NewDHCPBalancingAlgorithm(4)
	require.NoError(t, err)
	require.Nil(t, algo)

	handler, err := provider.NewHandler(nil, 4)
	require.NoError(t, err)
	require.Nil(t, handler)
}

func TestResolvedRelayIDPrefersFlag(t *testing.T) {
	original := *relayID
	t.Cleanup(func() { *relayID = original })

	*relayID = "relay-42"
	require.Equal(t, "relay-42", resolvedRelayID())
}

func TestResolvedRelayIDFallsBackToHostname(t *testing.T) {
	original := *relayID
	t.Cleanup(func() { *relayID = original })

	*relayID = ""
	host, err := os.Hostname()
	require.NoError(t, err)
	require.Equal(t, host, resolvedRelayID())
}

// With no store, a loaded Config keeps whatever override source the JSON produced.
func TestApplyOverrideStoreIsNoOpWithoutStore(t *testing.T) {
	config := &dhcplb.Config{}
	applyRuntimeState(config, nil, nil, nil, nil)
	require.Nil(t, config.SubnetOverrides)
}

// No DSN in the environment means the dynamic store stays off and the relay
// behaves exactly as it did before this feature existed.
func TestNewOverrideStoreDisabledWithoutDSN(t *testing.T) {
	originalEnv, originalSnap := *pgDSNEnv, *pgSnapshot
	t.Cleanup(func() { *pgDSNEnv, *pgSnapshot = originalEnv, originalSnap })

	*pgDSNEnv = "DHCPLB_TEST_UNSET_DSN_VAR"
	require.Empty(t, os.Getenv(*pgDSNEnv))

	store, err := newOverrideStore(t.Context(), nil)
	require.NoError(t, err)
	require.Nil(t, store)
}

// A DSN without a snapshot path is refused: without one, a relay restarting
// during a database outage would come up with nothing to serve.
func TestNewOverrideStoreRequiresSnapshotPath(t *testing.T) {
	originalEnv, originalSnap := *pgDSNEnv, *pgSnapshot
	t.Cleanup(func() { *pgDSNEnv, *pgSnapshot = originalEnv, originalSnap })

	*pgDSNEnv = "DHCPLB_TEST_DSN_FOR_SNAPSHOT_CHECK"
	t.Setenv(*pgDSNEnv, "postgres://user@localhost:5432/db")
	*pgSnapshot = ""

	store, err := newOverrideStore(t.Context(), nil)
	require.Error(t, err)
	require.Nil(t, store)
	require.Contains(t, err.Error(), "-pg-snapshot")
}

// The relay uses its own registry, so the standard Go and process collectors have
// to be registered explicitly or dashboards expecting them see nothing.
func TestRegisterRuntimeCollectors(t *testing.T) {
	reg := prometheus.NewRegistry()
	require.NoError(t, registerRuntimeCollectors(reg))

	families, err := reg.Gather()
	require.NoError(t, err)

	names := make(map[string]bool, len(families))
	for _, f := range families {
		names[f.GetName()] = true
	}

	// A representative metric from each collector.
	require.True(t, names["go_goroutines"], "the Go collector should be registered")
	require.True(t, names["go_memstats_alloc_bytes"], "Go memory stats should be present")
	require.True(t, names["process_open_fds"], "the process collector should be registered")
}

// Registering twice must report the duplicate rather than panic, since the caller
// logs and carries on serving DHCP.
func TestRegisterRuntimeCollectorsRejectsDuplicates(t *testing.T) {
	reg := prometheus.NewRegistry()
	require.NoError(t, registerRuntimeCollectors(reg))
	require.Error(t, registerRuntimeCollectors(reg))
}

// The override series and the runtime series must coexist on one registry: that
// combination is what a scrape actually returns.
func TestRuntimeAndOverrideMetricsCoexist(t *testing.T) {
	reg := prometheus.NewRegistry()
	require.NoError(t, registerRuntimeCollectors(reg))
	pgstore.NewMetrics(reg, "relay-test", 4)

	families, err := reg.Gather()
	require.NoError(t, err)

	names := make(map[string]bool, len(families))
	for _, f := range families {
		names[f.GetName()] = true
	}
	require.True(t, names["go_goroutines"])
	require.True(t, names["dhcplb_overrides_applied_version"])
}

// Every loaded config must carry the one process-wide BackendState, or a reload
// would hand the new algorithm a blank view of backend health.
func TestApplyRuntimeStateAttachesBackends(t *testing.T) {
	backends := dhcplb.NewBackendState()
	first, second := &dhcplb.Config{}, &dhcplb.Config{}
	applyRuntimeState(first, nil, nil, backends, nil)
	applyRuntimeState(second, nil, nil, backends, nil)
	require.Same(t, backends, first.Backends)
	require.Same(t, backends, second.Backends)
}

func withHealthFlags(t *testing.T, addr string, family int) {
	t.Helper()
	origAddr, origEnv, origVersion, origFile := *healthAddr, *healthTokenEnv, *version, *healthStateFile
	t.Cleanup(func() {
		*healthAddr, *healthTokenEnv, *version, *healthStateFile = origAddr, origEnv, origVersion, origFile
	})
	*healthAddr, *version = addr, family
	*healthTokenEnv = "DHCPLB_TEST_HEALTH_TOKEN"
	*healthStateFile = filepath.Join(t.TempDir(), "health.json")
}

func TestServeHealthOffByDefault(t *testing.T) {
	withHealthFlags(t, "", 4)
	require.NoError(t, serveHealth(dhcplb.NewBackendState(), nil, nil, nil))
}

func TestServeHealthRefusesEmptyToken(t *testing.T) {
	withHealthFlags(t, "127.0.0.1:0", 4)
	t.Setenv("DHCPLB_TEST_HEALTH_TOKEN", "")
	err := serveHealth(dhcplb.NewBackendState(), nil, nil, nil)
	require.ErrorContains(t, err, "DHCPLB_TEST_HEALTH_TOKEN")
}

func TestServeHealthRefusesV6(t *testing.T) {
	withHealthFlags(t, "127.0.0.1:0", 6)
	t.Setenv("DHCPLB_TEST_HEALTH_TOKEN", "x")
	require.ErrorContains(t, serveHealth(dhcplb.NewBackendState(), nil, nil, nil), "DHCPv4-only")
}

func TestServeHealthRefusesUnbindableAddress(t *testing.T) {
	withHealthFlags(t, "192.0.2.1:9200", 4) // TEST-NET-1, never local
	t.Setenv("DHCPLB_TEST_HEALTH_TOKEN", "x")
	require.Error(t, serveHealth(dhcplb.NewBackendState(), nil, nil, nil))
}

func TestServeHealthRequiresStateFile(t *testing.T) {
	withHealthFlags(t, "127.0.0.1:0", 4)
	*healthStateFile = ""
	t.Setenv("DHCPLB_TEST_HEALTH_TOKEN", "x")
	require.ErrorContains(t, serveHealth(dhcplb.NewBackendState(), nil, nil, nil), "-health-state-file")
}

// Saved marks must be in place before the relay serves anything.
func TestServeHealthLoadsStateFirst(t *testing.T) {
	withHealthFlags(t, "192.0.2.1:9200", 4) // unbindable: proves load ran before bind
	t.Setenv("DHCPLB_TEST_HEALTH_TOKEN", "x")
	seed := dhcplb.NewBackendState()
	seed.Report(dhcplb.HealthReport{Address: net.ParseIP("10.0.0.1"), Port: 67, ObservedAt: time.Unix(1, 0)})
	require.NoError(t, dhcplb.NewHealthStateFile(*healthStateFile, nil).Save(seed))

	backends := dhcplb.NewBackendState()
	require.Error(t, serveHealth(backends, nil, nil, nil))
	require.False(t, backends.Up(dhcplb.NewDHCPServer("b", net.ParseIP("10.0.0.1"), 67)))
}

// noBackends is a sourcer with empty pools, enough for a status to compute.
type noBackends struct{}

func (noBackends) GetStableServers() ([]*dhcplb.DHCPServer, error)         { return nil, nil }
func (noBackends) GetRCServers() ([]*dhcplb.DHCPServer, error)             { return nil, nil }
func (noBackends) GetServersFromTier(string) ([]*dhcplb.DHCPServer, error) { return nil, nil }

// The health API starts before the first config loads; the initial load and
// every reload must reach the status view, or /v1/status answers 503 forever.
func TestApplyRuntimeStateSetsStatusView(t *testing.T) {
	backends := dhcplb.NewBackendState()
	view := dhcplb.NewStatusView(4, backends)
	_, err := view.Status()
	require.Error(t, err)
	applyRuntimeState(&dhcplb.Config{HostSourcer: noBackends{}}, nil, nil, backends, view)
	_, err = view.Status()
	require.NoError(t, err)
}

func TestServeHealthRegistersStatusGauges(t *testing.T) {
	withHealthFlags(t, "127.0.0.1:0", 4)
	t.Setenv("DHCPLB_TEST_HEALTH_TOKEN", "x")
	backends := dhcplb.NewBackendState()
	view := dhcplb.NewStatusView(4, backends)
	view.Set(&dhcplb.Config{HostSourcer: noBackends{}})
	reg := prometheus.NewRegistry()
	require.NoError(t, serveHealth(backends, nil, view, reg))
	families, err := reg.Gather()
	require.NoError(t, err)
	names := make(map[string]bool, len(families))
	for _, f := range families {
		names[f.GetName()] = true
	}
	require.True(t, names["dhcplb_backends_all_down"])
}

// With the health API off nothing can be marked down, so no status gauges.
func TestServeHealthOffRegistersNoStatusGauges(t *testing.T) {
	withHealthFlags(t, "", 4)
	reg := prometheus.NewRegistry()
	view := dhcplb.NewStatusView(4, dhcplb.NewBackendState())
	require.NoError(t, serveHealth(dhcplb.NewBackendState(), nil, view, reg))
	families, err := reg.Gather()
	require.NoError(t, err)
	require.Empty(t, families)
}

func TestServeHealthRefusesUnwritableStateDir(t *testing.T) {
	withHealthFlags(t, "127.0.0.1:0", 4)
	*healthStateFile = filepath.Join(t.TempDir(), "missing-dir", "health.json")
	t.Setenv("DHCPLB_TEST_HEALTH_TOKEN", "x")
	require.ErrorContains(t, serveHealth(dhcplb.NewBackendState(), nil, nil, nil), "-health-state-file")
}
