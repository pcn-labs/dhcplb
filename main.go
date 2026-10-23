/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"time"

	"github.com/golang/glog"
	dhcplb "github.com/meta/dhcplb/lib"
	"github.com/meta/dhcplb/lib/pgstore"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// defaultDSNEnv is the environment variable consulted for the PostgreSQL
// connection string. The DSN is taken from the environment rather than a flag or
// the JSON config so a password never appears in a process listing or a
// config file.
const defaultDSNEnv = "DHCPLB_PG_DSN"

// defaultHealthTokenEnv is the environment variable consulted for the backend
// health API's bearer token, for the same reason the DSN comes from the
// environment: a secret never appears in a process listing or a config file.
const defaultHealthTokenEnv = "DHCPLB_HEALTH_TOKEN"

// Program parameters
var (
	version       = flag.Int("version", 4, "Run in v4/v6 mode")
	configPath    = flag.String("config", "", "Path to JSON config file")
	overridesPath = flag.String("overrides", "", "Path to JSON overrides file")
	pprofPort     = flag.Int("pprof", 0, "Port to run pprof HTTP server on")
	serverMode    = flag.Bool("server", false, "Run in server mode. The default is relay mode.")

	// PostgreSQL-backed dynamic overrides. Only used when the config's
	// host_sourcer is "pg:".
	pgDSNEnv = flag.String("pg-dsn-env", defaultDSNEnv,
		"Name of the environment variable holding the PostgreSQL DSN")
	pgSnapshot = flag.String("pg-snapshot", "",
		"Path to the last-known-good override snapshot. Required with a pg: host_sourcer")
	pgCoalesce = flag.Duration("pg-coalesce", pgstore.DefaultCoalesce,
		"Window over which override changes are batched before being applied")
	pgResync = flag.Duration("pg-resync", pgstore.DefaultResync,
		"How often to check for changes regardless of notifications")
	pgListenPing = flag.Duration("pg-listen-ping", pgstore.DefaultListenPing,
		"How often to ping the idle change-notification connection, so a proxy or "+
			"firewall in front of the database does not reap it as inactive")
	pgPageSize = flag.Int("pg-page-size", 0,
		"Maximum rows fetched per query, 0 for the default")
	metricsAddr = flag.String("metrics-addr", "",
		"Address to serve Prometheus metrics on, e.g. :9100. Empty disables metrics")
	relayID = flag.String("relay-id", "",
		"Identity reported in metrics. Defaults to the hostname")
	printSchema = flag.Bool("print-schema", false,
		"Print the override schema SQL to stdout and exit. Applies nothing; pipe it "+
			"to psql yourself")
	healthAddr = flag.String("health-addr", "",
		"Address to serve the backend health API on, e.g. 10.0.0.5:9200. Empty "+
			"disables it. DHCPv4 only; bind it to a management address")
	healthTokenEnv = flag.String("health-token-env", defaultHealthTokenEnv,
		"Name of the environment variable holding the backend health API bearer token")
	healthStateFile = flag.String("health-state-file", "",
		"Where the backend health API saves its state, so health marks survive a "+
			"restart. Required with -health-addr")
)

func main() {
	flag.Parse()
	if err := flag.Lookup("logtostderr").Value.Set("true"); err != nil {
		glog.Exitf("Failed to set logtostderr: %s", err)
	}

	// Emitting the schema needs no config and touches no database. dhcplb never
	// applies DDL itself; provisioning stays an explicit operator step.
	if *printSchema {
		if _, err := os.Stdout.WriteString(pgstore.SchemaSQL); err != nil {
			glog.Exitf("Failed to write schema: %s", err)
		}
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if *configPath == "" {
		glog.Exit("Config file is necessary")
	}

	if *pprofPort != 0 {
		go func() {
			glog.Infof("Started pprof server on port %d", *pprofPort)
			server := &http.Server{
				Addr:              fmt.Sprintf(":%d", *pprofPort),
				ReadHeaderTimeout: 10 * time.Second,
			}
			if err := server.ListenAndServe(); err != nil {
				glog.Exit("Error starting pprof server: ", err)
			}
		}()
	}

	logger := NewGlogLogger()

	registry := prometheus.NewRegistry()
	// One view of backend health for the life of the process, fed by the
	// health API and restored from its state file.
	backends := dhcplb.NewBackendState()
	healthMetrics := dhcplb.NewHealthMetrics(registry, resolvedRelayID(), *version, backends)
	store, err := newOverrideStore(ctx, registry)
	if err != nil {
		// Refusing to start beats coming up with no rules and no backends, which
		// looks healthy while dropping everything it should have routed.
		glog.Exitf("Failed to start the PostgreSQL override store: %s", err)
	}
	if store != nil {
		defer func() {
			if err := store.Close(); err != nil {
				glog.Errorf("Error closing override store: %s", err)
			}
		}()
	}
	selection := dhcplb.NewSelectionMetrics(registry, resolvedRelayID(), *version)
	serveMetrics(registry)
	status := dhcplb.NewStatusView(*version, backends)
	if err := serveHealth(backends, healthMetrics, status, registry); err != nil {
		glog.Exitf("Failed to start the backend health API: %s", err)
	}

	provider := NewDefaultConfigProvider()
	if store != nil {
		provider = NewPGConfigProvider(store)
	}

	// load initial config
	config, err := dhcplb.LoadConfig(
		*configPath, *overridesPath, *version, provider)
	if err != nil {
		glog.Exitf("Failed to load config: %s", err)
	}
	applyRuntimeState(config, store, selection, backends, status)

	// start watching config
	configChan, err := dhcplb.WatchConfig(
		*configPath, *overridesPath, *version, provider)
	if err != nil {
		glog.Exitf("Failed to watch config: %s", err)
	}

	// Every listen socket is bound with FREEBIND, so an anycast VIP that is not
	// on the host yet binds anyway -- there is nothing to wait or retry for.
	listenMetrics := dhcplb.NewListenerMetrics(registry, resolvedRelayID(), *version)
	server, err := dhcplb.NewServer(ctx, config, *serverMode, logger, listenMetrics)
	if err != nil {
		glog.Exit(err)
	}

	// update server config whenever file changes
	go func() {
		for config := range configChan {
			glog.Info("Config changed")
			// A reload rebuilds Config from the files, which resets the override
			// source back to whatever the JSON held and drops the metrics handle.
			// Re-attaching both keeps dynamic rules and counters in effect across
			// a config reload.
			applyRuntimeState(config, store, selection, backends, status)
			server.SetConfig(config)
		}
	}()

	glog.Infof("Starting dhcplb in v%d mode", *version)
	glog.Exit(server.ListenAndServe(ctx))
}

// newOverrideStore builds the PostgreSQL override store when a DSN is present in
// the environment, and returns nil when it is not so the file-based paths keep
// working unchanged.
func newOverrideStore(
	ctx context.Context, registry prometheus.Registerer,
) (*pgstore.Store, error) {
	dsn := os.Getenv(*pgDSNEnv)
	if dsn == "" {
		glog.Infof("%s is unset; dynamic PostgreSQL overrides are disabled", *pgDSNEnv)
		return nil, nil
	}
	if *pgSnapshot == "" {
		return nil, fmt.Errorf(
			"-pg-snapshot is required when %s is set, so a relay restarting during a "+
				"database outage has last-known-good state to serve", *pgDSNEnv)
	}

	store, err := pgstore.New(ctx, pgstore.Options{
		DSN:          dsn,
		SnapshotPath: *pgSnapshot,
		RelayID:      *relayID,
		Family:       *version,
		PageSize:     *pgPageSize,
		Coalesce:     *pgCoalesce,
		Resync:       *pgResync,
		ListenPing:   *pgListenPing,
		Metrics:      pgstore.NewMetrics(registry, resolvedRelayID(), *version),
	})
	if err != nil {
		return nil, err
	}
	glog.Infof("Dynamic PostgreSQL overrides enabled, snapshot at %s", *pgSnapshot)
	return store, nil
}

// applyRuntimeState points a freshly loaded Config at the live override source
// and the selection counters and backend health. A reload rebuilds Config from
// the files, which resets them back to their zero values; re-attaching here
// keeps dynamic rules, metrics and backend health in effect across a reload.
// The finished Config is then handed to status (if not nil), so the backend
// status follows the initial load and every reload.
func applyRuntimeState(
	config *dhcplb.Config, store *pgstore.Store, selection *dhcplb.SelectionMetrics,
	backends *dhcplb.BackendState, status *dhcplb.StatusView,
) {
	config.Selection = selection
	config.Backends = backends
	if store != nil {
		config.SubnetOverrides = store.OverrideView()
	}
	if status != nil {
		status.Set(config)
	}
}

// resolvedRelayID returns the configured relay identity, falling back to the
// hostname so metrics are always distinguishable between relays.
func resolvedRelayID() string {
	if *relayID != "" {
		return *relayID
	}
	host, err := os.Hostname()
	if err != nil {
		glog.Errorf("Cannot determine hostname for relay id: %s", err)
		return "unknown"
	}
	return host
}

// registerRuntimeCollectors adds the standard Go runtime and process collectors.
//
// The relay uses its own registry rather than the default one, so these are not
// present unless registered explicitly. Without them the endpoint would carry only
// the override series, and a relay with no database configured would serve an
// entirely empty page — indistinguishable from a healthy relay with nothing to
// report.
func registerRuntimeCollectors(reg prometheus.Registerer) error {
	if err := reg.Register(collectors.NewGoCollector()); err != nil {
		return fmt.Errorf("registering Go collector: %w", err)
	}
	err := reg.Register(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	if err != nil {
		return fmt.Errorf("registering process collector: %w", err)
	}
	return nil
}

// serveMetrics exposes the Prometheus endpoint platform services scrape to learn
// each relay's applied override version.
func serveMetrics(registry *prometheus.Registry) {
	if *metricsAddr == "" {
		return
	}
	// A metrics problem must never stop the relay serving DHCP, so this is logged
	// rather than fatal.
	if err := registerRuntimeCollectors(registry); err != nil {
		glog.Errorf("Not exposing runtime metrics: %s", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	server := &http.Server{
		Addr:              *metricsAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		glog.Infof("Serving metrics on %s/metrics", *metricsAddr)
		if err := server.ListenAndServe(); err != nil {
			glog.Errorf("Metrics server stopped: %s", err)
		}
	}()
}

// serveHealth starts the backend health API when -health-addr is set. It binds
// before returning, so a bad address stops startup rather than failing quietly
// in the background; it refuses to serve without a token or a state file, and
// loads the saved state before binding. The same listener serves status as
// token-free GET /v1/status, and reg (if not nil) gets the status gauges.
func serveHealth(
	backends *dhcplb.BackendState, m *dhcplb.HealthMetrics, status *dhcplb.StatusView,
	reg prometheus.Registerer,
) error {
	if *healthAddr == "" {
		return nil
	}
	if *version != 4 {
		return fmt.Errorf("-health-addr is DHCPv4-only")
	}
	token := os.Getenv(*healthTokenEnv)
	if token == "" {
		return fmt.Errorf("-health-addr is set but %s is empty; refusing to serve "+
			"the health API without a token", *healthTokenEnv)
	}
	if *healthStateFile == "" {
		return fmt.Errorf("-health-addr is set but -health-state-file is not; the " +
			"sidecar reports only on a flip, so marks lost in a restart would not come back")
	}
	// Saved marks go in before the listener accepts, and serveHealth runs
	// before the DHCP server starts, so nothing is served on a blank view.
	file := dhcplb.NewHealthStateFile(*healthStateFile, m)
	file.Load(backends)
	if err := file.CheckWritable(); err != nil {
		return fmt.Errorf("-health-state-file %s cannot be written: %w", *healthStateFile, err)
	}
	ln, err := net.Listen("tcp", *healthAddr)
	if err != nil {
		return fmt.Errorf("binding %s: %w", *healthAddr, err)
	}
	if reg != nil {
		dhcplb.NewBackendStatusMetrics(reg, resolvedRelayID(), *version, status)
	}
	server := &http.Server{
		Handler:           dhcplb.NewHealthHandler(backends, *version, token, m, file, status),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		glog.Infof("Serving the backend health API on %s", ln.Addr())
		if err := server.Serve(ln); err != nil {
			glog.Errorf("Backend health API stopped: %s", err)
		}
	}()
	return nil
}
