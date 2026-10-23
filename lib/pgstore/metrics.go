/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package pgstore

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics is the relay's side of the contract with platform services.
//
// AppliedVersion is the load-bearing one: it reports the version actually in the
// live routing table, never the last version fetched. Platform services take the
// minimum across the fleet to decide which tombstones are safe to purge, so
// reporting a version the relay has not applied would let notes be binned that it
// still needs.
//
// A relay that is switched off publishes nothing at all. Absence must therefore
// block purging rather than be ignored — that is the one failure mode this
// contract cannot defend against on its own.
type Metrics struct {
	appliedVersion  prometheus.Gauge
	lastSyncTime    prometheus.Gauge
	lastSyncReset   prometheus.Gauge
	fromSnapshot    prometheus.Gauge
	rules           prometheus.Gauge
	tiers           prometheus.Gauge
	servers         prometheus.Gauge
	syncFailures    prometheus.Counter
	consecutiveFail prometheus.Gauge
	rulesRejected   prometheus.Gauge
	fullReads       prometheus.Counter
	deltaSyncs      prometheus.Counter
	queryTime       *prometheus.HistogramVec
}

// Query kinds recorded by the duration histogram.
const (
	queryKindVersion = "version" // the cheap version and watermark check
	queryKindDelta   = "delta"   // rows newer than the cursor
	queryKindFull    = "full"    // the entire live table
)

// NewMetrics registers the override sync collectors. Every series is labelled
// with the relay identity and address family, because a host runs one process per
// family and the platform needs to tell them apart.
func NewMetrics(reg prometheus.Registerer, relayID string, family int) *Metrics {
	labels := prometheus.Labels{
		"relay_id": relayID,
		"family":   strconv.Itoa(family),
	}
	factory := func(name, help string) prometheus.Gauge {
		return prometheus.NewGauge(prometheus.GaugeOpts{
			Name: name, Help: help, ConstLabels: labels,
		})
	}

	m := &Metrics{
		appliedVersion: factory("dhcplb_overrides_applied_version",
			"Change version currently in the live routing table (not the last fetched)."),
		lastSyncTime: factory("dhcplb_overrides_last_sync_unixtime",
			"Unix time of the last successful sync."),
		lastSyncReset: factory("dhcplb_overrides_last_sync_was_reset",
			"1 if the last successful sync was a full reset, 0 if it was a delta."),
		fromSnapshot: factory("dhcplb_overrides_serving_from_snapshot",
			"1 while serving state loaded from the on-disk snapshot rather than the database."),
		rules: factory("dhcplb_overrides_rules",
			"Number of subnet override rules being served."),
		tiers: factory("dhcplb_overrides_tiers",
			"Number of tiers with at least one live member."),
		servers: factory("dhcplb_overrides_servers",
			"Number of usable backend servers across all pools and tiers."),
		consecutiveFail: factory("dhcplb_overrides_consecutive_sync_failures",
			"Consecutive failed sync attempts; resets to 0 on success."),
		rulesRejected: factory("dhcplb_overrides_rules_rejected",
			"Rules dropped at load time in the most recent sync."),
		syncFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name:        "dhcplb_overrides_sync_failures_total",
			Help:        "Total failed sync attempts.",
			ConstLabels: labels,
		}),
		fullReads: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dhcplb_overrides_full_reads_total",
			Help: "Total full table re-reads. Expected to stay flat in steady state; " +
				"a rising rate means cursors are being invalidated.",
			ConstLabels: labels,
		}),
		deltaSyncs: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dhcplb_overrides_delta_syncs_total",
			Help: "Total delta syncs that applied rows, for comparison against " +
				"full reads.",
			ConstLabels: labels,
		}),
		queryTime: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "dhcplb_overrides_query_duration_seconds",
			Help: "Time spent in the database per read, by kind. A full read " +
				"includes every page of the paged query.",
			ConstLabels: labels,
			// 0.5ms to ~8s: an idle delta is sub-millisecond, while a full read of a
			// large table is measured in seconds, so the range has to span both.
			Buckets: prometheus.ExponentialBuckets(0.0005, 2, 15),
		}, []string{"kind"}),
	}

	if reg != nil {
		reg.MustRegister(
			m.appliedVersion, m.lastSyncTime, m.lastSyncReset, m.fromSnapshot,
			m.rules, m.tiers, m.servers, m.consecutiveFail, m.rulesRejected,
			m.syncFailures, m.fullReads, m.deltaSyncs, m.queryTime,
		)
	}
	return m
}

// observeQuery records how long a database read took. Only successful reads are
// recorded: a failed query is usually a timeout, whose duration would say more
// about the deadline than about the database.
func (m *Metrics) observeQuery(kind string, d time.Duration) {
	if m == nil {
		return
	}
	m.queryTime.WithLabelValues(kind).Observe(d.Seconds())
}

// observeFullRead counts a completed full table re-read.
//
// Counted where the read happens rather than where a snapshot is published, so
// restoring from the on-disk snapshot — which reads no rows at all — does not
// inflate it.
func (m *Metrics) observeFullRead() {
	if m == nil {
		return
	}
	m.fullReads.Inc()
}

// observeDeltaSync counts a delta that applied rows.
func (m *Metrics) observeDeltaSync() {
	if m == nil {
		return
	}
	m.deltaSyncs.Inc()
}

// observeApplied records a successful sync. It is the only thing that moves the
// applied-version gauge, so a fetch that fails to apply cannot advance it.
func (m *Metrics) observeApplied(snap *Snapshot, wasReset, fromSnapshot bool) {
	if m == nil || snap == nil {
		return
	}
	m.appliedVersion.Set(float64(snap.Version))
	m.lastSyncTime.Set(float64(time.Now().Unix()))
	m.lastSyncReset.Set(boolGauge(wasReset))
	m.fromSnapshot.Set(boolGauge(fromSnapshot))
	m.rules.Set(float64(snap.Rules.Len()))
	m.tiers.Set(float64(len(snap.Tiers)))
	m.servers.Set(float64(countServers(snap)))
	m.rulesRejected.Set(float64(snap.Rejected))
	m.consecutiveFail.Set(0)
}

// observeFailure records a failed sync attempt, leaving the applied version
// untouched because the live routing table has not changed.
func (m *Metrics) observeFailure(consecutive int) {
	if m == nil {
		return
	}
	m.syncFailures.Inc()
	m.consecutiveFail.Set(float64(consecutive))
}

// countServers counts distinct usable servers across the pools and tiers.
func countServers(snap *Snapshot) int {
	seen := make(map[string]struct{})
	for _, s := range snap.Stable {
		seen[s.Hostname] = struct{}{}
	}
	for _, s := range snap.RC {
		seen[s.Hostname] = struct{}{}
	}
	for _, info := range snap.Tiers {
		for _, s := range info.Servers {
			seen[s.Hostname] = struct{}{}
		}
	}
	return len(seen)
}

// boolGauge renders a boolean as the 1/0 a gauge expects.
func boolGauge(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
