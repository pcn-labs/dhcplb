/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
)

// Selection stages, in the order selectDestinationServer tries them.
const (
	stageMAC     = "mac"
	stageCIDR    = "cidr"
	stageGiaddr  = "giaddr"
	stageBalance = "balance"
)

// Results for a packet carrying option 54 (server identifier). A packet without
// it is not counted: that is most traffic, and it says nothing.
const (
	serverIDNamed   = "named"   // sent to the backend it names
	serverIDUnknown = "unknown" // names no candidate backend, so hashed
	serverIDDown    = "down"    // names a backend marked down, so hashed
)

// SelectionMetrics records how packets reached a backend.
//
// The load-bearing one is opt118: a relay can announce a subnet, find no exact
// rule, fall through to a giaddr rule pointing somewhere else, and route
// perfectly successfully to the wrong tier. That is working as designed and
// invisible without a counter. A rising no_exact_rule against a flat cidr means
// the override table has drifted from what the relay estate is announcing.
type SelectionMetrics struct {
	stage    *prometheus.CounterVec
	opt118   *prometheus.CounterVec
	serverID *prometheus.CounterVec
	fanout   prometheus.Counter
	allDown  *prometheus.CounterVec
}

// NewSelectionMetrics registers the selection counters. Series are labelled with
// the relay identity and address family for the same reason the override sync
// metrics are: a host runs one process per family.
func NewSelectionMetrics(
	reg prometheus.Registerer, relayID string, family int,
) *SelectionMetrics {
	labels := prometheus.Labels{
		"relay_id": relayID,
		"family":   strconv.Itoa(family),
	}
	m := &SelectionMetrics{
		stage: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dhcplb_selection_stage_total",
			Help: "Packets routed, by the stage that chose the backend: mac, " +
				"cidr (RFC 3011 option 118), giaddr, or balance.",
			ConstLabels: labels,
		}, []string{"stage"}),
		opt118: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dhcplb_selection_opt118_ignored_total",
			Help: "Packets carrying option 118 whose subnet was not used, by " +
				"reason: malformed, no_giaddr (not relayed, so not trusted), or " +
				"no_exact_rule (no live rule for the announced prefix).",
			ConstLabels: labels,
		}, []string{"reason"}),
		serverID: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dhcplb_selection_server_id_total",
			Help: "DHCPv4 packets carrying option 54 (server identifier), by " +
				"result: named (sent to the backend it names), unknown (names no " +
				"candidate backend, e.g. a relay using RFC 5107 server-id-override, " +
				"so hashed), or down (names a backend marked down, so hashed; the " +
				"receiving Kea will drop it).",
			ConstLabels: labels,
		}, []string{"result"}),
		fanout: prometheus.NewCounter(prometheus.CounterOpts{
			Name:        "dhcplb_selection_fanout_total",
			Help:        "Packets routed to a fan-out tier, counted once per packet however many members it was sent to.",
			ConstLabels: labels,
		}),
		allDown: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dhcplb_selection_all_down_total",
			Help: "Packets that met a group whose every member is marked down, by kind " +
				"(pool or tier), name (stable, rc, or the tier name) and action (the " +
				"group's all-down policy: open, closed or fallthrough).",
			ConstLabels: labels,
		}, []string{"kind", "name", "action"}),
	}
	if reg != nil {
		reg.MustRegister(m.stage, m.opt118, m.serverID, m.fanout, m.allDown)
	}
	return m
}

// observeStage counts a packet against the stage that chose its backend.
func (m *SelectionMetrics) observeStage(stage string) {
	if m == nil {
		return
	}
	m.stage.WithLabelValues(stage).Inc()
}

// observeIgnored counts an option 118 that was present but not acted on.
//
// cidrOK and cidrAbsent are dropped: the first is not an ignore at all, and the
// second is the overwhelmingly common case, which would swamp the series and
// tell nobody anything.
func (m *SelectionMetrics) observeIgnored(reason cidrReason) {
	if m == nil || reason == cidrOK || reason == cidrAbsent {
		return
	}
	m.opt118.WithLabelValues(string(reason)).Inc()
}

// observeServerID counts how a packet's option 54 was used.
func (m *SelectionMetrics) observeServerID(result string) {
	if m == nil {
		return
	}
	m.serverID.WithLabelValues(result).Inc()
}

// observeAllDown counts one packet that met an all-marked-down group.
func (m *SelectionMetrics) observeAllDown(kind, name string, action AllDownPolicy) {
	if m == nil {
		return
	}
	m.allDown.WithLabelValues(kind, name, string(action)).Inc()
}

// observeFanOut counts one packet routed to a fan-out tier.
func (m *SelectionMetrics) observeFanOut() {
	if m == nil {
		return
	}
	m.fanout.Inc()
}
