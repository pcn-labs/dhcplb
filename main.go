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
	applyRuntimeState(config, store, selection)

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
			applyRuntimeState(config, store, selection)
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
// and the selection counters. A reload rebuilds Config from the files, which
// resets both back to their zero values; re-attaching here keeps dynamic rules
// and metrics in effect across a reload.
func applyRuntimeState(
	config *dhcplb.Config, store *pgstore.Store, selection *dhcplb.SelectionMetrics,
) {
	config.Selection = selection
	if store == nil {
		return
	}
	config.SubnetOverrides = store.OverrideView()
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
