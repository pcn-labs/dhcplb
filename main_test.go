/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package main

import (
	"os"
	"testing"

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
	applyRuntimeState(config, nil, nil)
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
