/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"net"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// A nil *SelectionMetrics is the state of every Config built without a registry,
// including all of the selection tests. It must be inert, not a panic.
func TestSelectionMetricsNilIsInert(t *testing.T) {
	var m *SelectionMetrics
	m.observeStage(stageCIDR)
	m.observeIgnored(cidrMalformed)
	m.observeServerID(serverIDNamed)
	m.observeFanOut()
	m.observeAllDown("pool", "stable", AllDownOpen)
}

func TestSelectionMetricsCountsServerIDAndFanOut(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewSelectionMetrics(reg, "relay1", 4)

	m.observeServerID(serverIDNamed)
	m.observeServerID(serverIDNamed)
	m.observeServerID(serverIDUnknown)
	m.observeServerID(serverIDDown)
	m.observeFanOut()

	if got := testutil.ToFloat64(m.serverID.WithLabelValues(serverIDNamed)); got != 2 {
		t.Fatalf("named count = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.serverID.WithLabelValues(serverIDUnknown)); got != 1 {
		t.Fatalf("unknown count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.serverID.WithLabelValues(serverIDDown)); got != 1 {
		t.Fatalf("down count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.fanout); got != 1 {
		t.Fatalf("fanout count = %v, want 1", got)
	}
	body := metricNames(t, reg)
	for _, want := range []string{"dhcplb_selection_server_id_total", "dhcplb_selection_fanout_total"} {
		if !strings.Contains(body, want) {
			t.Fatalf("%s not registered:\n%s", want, body)
		}
	}
}

func TestSelectionMetricsCountsStages(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewSelectionMetrics(reg, "relay1", 4)

	m.observeStage(stageCIDR)
	m.observeStage(stageCIDR)
	m.observeStage(stageGiaddr)

	if got := testutil.ToFloat64(m.stage.WithLabelValues(stageCIDR)); got != 2 {
		t.Fatalf("cidr stage count = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.stage.WithLabelValues(stageGiaddr)); got != 1 {
		t.Fatalf("giaddr stage count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.stage.WithLabelValues(stageMAC)); got != 0 {
		t.Fatalf("mac stage count = %v, want 0", got)
	}
}

// cidrAbsent is the overwhelmingly common case and must not be counted, or the
// series is dominated by "this packet had no option 118".
func TestSelectionMetricsIgnoresAbsentAndOK(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewSelectionMetrics(reg, "relay1", 4)

	m.observeIgnored(cidrAbsent)
	m.observeIgnored(cidrOK)
	m.observeIgnored(cidrMalformed)
	m.observeIgnored(cidrNoGiaddr)
	m.observeIgnored(cidrNoExactRule)

	body := metricNames(t, reg)
	for _, unwanted := range []string{`reason="absent"`, `reason="ok"`} {
		if strings.Contains(body, unwanted) {
			t.Fatalf("counter carries %s, which should never be recorded:\n%s", unwanted, body)
		}
	}
	if got := testutil.ToFloat64(m.opt118.WithLabelValues(string(cidrMalformed))); got != 1 {
		t.Fatalf("malformed count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.opt118.WithLabelValues(string(cidrNoGiaddr))); got != 1 {
		t.Fatalf("no_giaddr count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.opt118.WithLabelValues(string(cidrNoExactRule))); got != 1 {
		t.Fatalf("no_exact_rule count = %v, want 1", got)
	}
}

// Selection must record which stage actually chose the server.
func TestSelectDestinationServerRecordsStage(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewSelectionMetrics(reg, "relay1", 4)
	cfg := &Config{
		Version:   4,
		Algorithm: &fakeAlgo{lbServer: NewDHCPServer("lb", net.ParseIP("10.0.0.99"), 67)},
		Selection: m,
		SubnetOverrides: subnetTrie(t, 4,
			SubnetOverride{Network: cidr(t, "10.0.0.0/24"), Override: Override{Host: "10.0.0.24"}},
			SubnetOverride{Network: cidr(t, "10.0.0.0/8"), Override: Override{Host: "10.0.0.8"}},
		),
	}

	// Exact CIDR hit.
	_, err := selectDestinationServer(cfg, &DHCPMessage{
		Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("10.9.9.9"),
		SubnetCIDR: cidr(t, "10.0.0.0/24"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// No exact rule for the /23, so giaddr decides — and the miss is counted.
	_, err = selectDestinationServer(cfg, &DHCPMessage{
		Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("10.9.9.9"),
		SubnetCIDR: cidr(t, "10.0.0.0/23"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Nothing matches at all: MAC, CIDR and giaddr all miss, so it is balanced.
	_, err = selectDestinationServer(cfg, &DHCPMessage{
		Mac: mustMAC(t, "aa:bb:cc:dd:ee:ff"), GatewayIP: net.ParseIP("172.30.0.1"),
	})
	if err != nil {
		t.Fatal(err)
	}

	if got := testutil.ToFloat64(m.stage.WithLabelValues(stageCIDR)); got != 1 {
		t.Fatalf("cidr stage count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.stage.WithLabelValues(stageGiaddr)); got != 1 {
		t.Fatalf("giaddr stage count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.stage.WithLabelValues(stageBalance)); got != 1 {
		t.Fatalf("balance stage count = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.opt118.WithLabelValues(string(cidrNoExactRule))); got != 1 {
		t.Fatalf("no_exact_rule count = %v, want 1", got)
	}
}

// metricNames renders the registry as text so label presence can be asserted.
func metricNames(t *testing.T, reg *prometheus.Registry) string {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %s", err)
	}
	var b strings.Builder
	for _, f := range families {
		for _, m := range f.GetMetric() {
			b.WriteString(f.GetName())
			for _, l := range m.GetLabel() {
				b.WriteString(" " + l.GetName() + `="` + l.GetValue() + `"`)
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}
