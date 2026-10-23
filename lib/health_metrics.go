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

// HealthMetrics counts backend-health reports and exposes each backend's state.
type HealthMetrics struct {
	reports   *prometheus.CounterVec
	stateFile *prometheus.CounterVec
}

// NewHealthMetrics registers the report counter and a dhcplb_backend_up gauge
// read from state at scrape time, so a backend no longer reported on simply
// stops appearing rather than lingering as a stale series.
func NewHealthMetrics(
	reg prometheus.Registerer, relayID string, family int, state *BackendState,
) *HealthMetrics {
	labels := prometheus.Labels{"relay_id": relayID, "family": strconv.Itoa(family)}
	m := &HealthMetrics{
		reports: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dhcplb_backend_health_reports_total",
			Help: "Backend health reports received over the health API, by result: " +
				"applied (became the backend's state), stale (older than the state " +
				"held, or a tie that is not a down), or ignored (an address of the " +
				"other family).",
			ConstLabels: labels,
		}, []string{"result"}),
		stateFile: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dhcplb_backend_health_state_file_errors_total",
			Help: "Backend health state file failures, by op: load (unreadable or " +
				"unusable at startup; started with every backend up) or save.",
			ConstLabels: labels,
		}, []string{"op"}),
	}
	if reg != nil {
		reg.MustRegister(m.reports, m.stateFile, &backendUpCollector{
			state: state,
			desc: prometheus.NewDesc("dhcplb_backend_up",
				"1 if the backend is up, 0 if marked down, for every backend the "+
					"health platform has reported on.",
				[]string{"backend"}, labels),
		})
	}
	return m
}

// observe adds n reports with one outcome.
func (m *HealthMetrics) observe(result ReportResult, n int) {
	if m == nil || n == 0 {
		return
	}
	m.reports.WithLabelValues(string(result)).Add(float64(n))
}

// stateFileError counts one failed load or save of the state file.
func (m *HealthMetrics) stateFileError(op string) {
	if m == nil {
		return
	}
	m.stateFile.WithLabelValues(op).Inc()
}

// NewBackendStatusMetrics registers gauges computed from view at scrape time:
// members and marked-down count per pool and tier, and the all-down verdict
// the anycast health check withdraws on. While the status cannot be computed
// (no config yet, a sourcer error) nothing is emitted.
func NewBackendStatusMetrics(reg prometheus.Registerer, relayID string, family int, view *StatusView) {
	labels := prometheus.Labels{"relay_id": relayID, "family": strconv.Itoa(family)}
	group := []string{"kind", "name"}
	reg.MustRegister(&backendStatusCollector{
		view: view,
		members: prometheus.NewDesc("dhcplb_backend_group_members",
			"Backends in a pool or tier.", group, labels),
		down: prometheus.NewDesc("dhcplb_backend_group_down",
			"Backends of a pool or tier marked down by the health intake.", group, labels),
		allDown: prometheus.NewDesc("dhcplb_backends_all_down",
			"1 when every distinct backend across all pools and tiers is marked "+
				"down (and there is at least one), else 0.", nil, labels),
	})
}

// backendStatusCollector renders a StatusView as gauges.
type backendStatusCollector struct {
	view                   *StatusView
	members, down, allDown *prometheus.Desc
}

func (c *backendStatusCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.members
	ch <- c.down
	ch <- c.allDown
}

func (c *backendStatusCollector) Collect(ch chan<- prometheus.Metric) {
	st, err := c.view.Status()
	if err != nil {
		return
	}
	for _, g := range st.Groups {
		ch <- prometheus.MustNewConstMetric(c.members, prometheus.GaugeValue, float64(g.Members), g.Kind, g.Name)
		ch <- prometheus.MustNewConstMetric(c.down, prometheus.GaugeValue, float64(g.Down), g.Kind, g.Name)
	}
	v := 0.0
	if st.AllDown {
		v = 1
	}
	ch <- prometheus.MustNewConstMetric(c.allDown, prometheus.GaugeValue, v)
}

// backendUpCollector renders BackendState as one gauge per held entry.
type backendUpCollector struct {
	state *BackendState
	desc  *prometheus.Desc
}

func (c *backendUpCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

func (c *backendUpCollector) Collect(ch chan<- prometheus.Metric) {
	for _, e := range c.state.Entries() {
		v := 0.0
		if e.Up {
			v = 1
		}
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, v, e.Key())
	}
}
