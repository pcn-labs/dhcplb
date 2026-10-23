/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testToken = "s3cret"

type healthFixture struct {
	state   *BackendState
	metrics *HealthMetrics
	reg     *prometheus.Registry
	file    *HealthStateFile
	path    string
	view    *StatusView
	handler http.Handler
}

func newHealthFixture(t *testing.T) healthFixture {
	t.Helper()
	reg := prometheus.NewRegistry()
	state := NewBackendState()
	m := NewHealthMetrics(reg, "relay1", 4, state)
	path := filepath.Join(t.TempDir(), "health.json")
	file := NewHealthStateFile(path, m)
	view := NewStatusView(4, state)
	return healthFixture{
		state: state, metrics: m, reg: reg, file: file, path: path, view: view,
		handler: NewHealthHandler(state, 4, testToken, m, file, view),
	}
}

// get sends an unauthenticated request to path.
func (f healthFixture) get(method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

// allDownFixture is a fixture whose view holds one stable backend, marked down.
func allDownFixture(t *testing.T) healthFixture {
	t.Helper()
	f := newHealthFixture(t)
	markDown(f.state, bA)
	f.view.Set(&Config{HostSourcer: &statusSourcer{stable: []*DHCPServer{bA}}})
	return f
}

// The status route is read by an anycast health check that holds no DHCPLB
// secret, so it must answer without a token.
func TestStatusRouteNeedsNoToken(t *testing.T) {
	rec := allDownFixture(t).get(http.MethodGet, "/v1/status")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	var got BackendStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.True(t, got.AllDown)
	assert.Equal(t, 4, got.Family)
	assert.Contains(t, rec.Body.String(), `"all_down":true`)
}

func TestStatusRouteUnavailableBeforeConfig(t *testing.T) {
	rec := newHealthFixture(t).get(http.MethodGet, "/v1/status")
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), "status unavailable")

	h := NewHealthHandler(NewBackendState(), 4, testToken, nil, nil, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestStatusRouteRejectsPost(t *testing.T) {
	rec := allDownFixture(t).get(http.MethodPost, "/v1/status")
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

// Exempting one route must not open the others: the POST sets marks.
func TestStatusRouteLeavesHealthRoutesGuarded(t *testing.T) {
	f := allDownFixture(t)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		assert.Equal(t, http.StatusUnauthorized, f.do(method, `{"reports": []}`, "").Code, method)
	}
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, "", testToken).Code)
}

func TestBackendStatusGauges(t *testing.T) {
	f := allDownFixture(t)
	reg := prometheus.NewRegistry()
	NewBackendStatusMetrics(reg, "relay1", 4, f.view)
	err := testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP dhcplb_backend_group_down Backends of a pool or tier marked down by the health intake.
# TYPE dhcplb_backend_group_down gauge
dhcplb_backend_group_down{family="4",kind="pool",name="rc",relay_id="relay1"} 0
dhcplb_backend_group_down{family="4",kind="pool",name="stable",relay_id="relay1"} 1
# HELP dhcplb_backend_group_members Backends in a pool or tier.
# TYPE dhcplb_backend_group_members gauge
dhcplb_backend_group_members{family="4",kind="pool",name="rc",relay_id="relay1"} 0
dhcplb_backend_group_members{family="4",kind="pool",name="stable",relay_id="relay1"} 1
# HELP dhcplb_backends_all_down 1 when every distinct backend across all pools and tiers is marked down (and there is at least one), else 0.
# TYPE dhcplb_backends_all_down gauge
dhcplb_backends_all_down{family="4",relay_id="relay1"} 1
`))
	require.NoError(t, err)

	empty := prometheus.NewRegistry()
	NewBackendStatusMetrics(empty, "relay1", 4, NewStatusView(4, NewBackendState()))
	n, err := testutil.GatherAndCount(empty)
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}

func (f healthFixture) do(method, body, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/v1/backends/health", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func TestHealthAPIRequiresToken(t *testing.T) {
	f := newHealthFixture(t)
	for _, token := range []string{"", "wrong"} {
		rec := f.do(http.MethodGet, "", token)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Equal(t, "Bearer", rec.Header().Get("WWW-Authenticate"))
	}
}

func TestHealthAPIEmptyTokenRejectsEverything(t *testing.T) {
	h := NewHealthHandler(NewBackendState(), 4, "", nil, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/v1/backends/health", nil)
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestHealthPostAppliesAndCounts(t *testing.T) {
	f := newHealthFixture(t)
	rec := f.do(http.MethodPost, `{"reports": [
		{"address": "10.0.0.2", "port": 67, "state": "down", "observed_at": "2026-10-07T10:00:00Z"},
		{"address": "2001:db8::2", "port": 547, "state": "down", "observed_at": "2026-10-07T10:00:00Z"}]}`, testToken)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"applied": 1, "stale": 0, "ignored": 1}`, rec.Body.String())
	assert.False(t, f.state.Up(testBackend("10.0.0.2", 67)))
	assert.Equal(t, 1.0, testutil.ToFloat64(f.metrics.reports.WithLabelValues("applied")))
	assert.Equal(t, 1.0, testutil.ToFloat64(f.metrics.reports.WithLabelValues("ignored")))

	rec = f.do(http.MethodPost, `{"reports": [
		{"address": "10.0.0.2", "port": 67, "state": "up", "observed_at": "2026-10-07T09:00:00Z"}]}`, testToken)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"applied": 0, "stale": 1, "ignored": 0}`, rec.Body.String())
}

func TestHealthPostRejectsWholeBatch(t *testing.T) {
	f := newHealthFixture(t)
	rec := f.do(http.MethodPost, `{"reports": [
		{"address": "10.0.0.2", "port": 67, "state": "down", "observed_at": "2026-10-07T10:00:00Z"},
		{"address": "10.0.0.3", "port": 0, "state": "down", "observed_at": "2026-10-07T10:00:00Z"}]}`, testToken)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "report 1")
	assert.True(t, f.state.Up(testBackend("10.0.0.2", 67)), "nothing may be applied from a rejected batch")
	assert.Empty(t, f.state.Entries())
}

func TestHealthPostRejectsBadInput(t *testing.T) {
	f := newHealthFixture(t)
	for name, body := range map[string]string{
		"not json":      `{"reports": [`,
		"unknown field": `{"reports": [], "extra": 1}`,
		"bad address":   `{"reports": [{"address": "10.0.0", "port": 67, "state": "down", "observed_at": "2026-10-07T10:00:00Z"}]}`,
		"bad state":     `{"reports": [{"address": "10.0.0.2", "port": 67, "state": "sideways", "observed_at": "2026-10-07T10:00:00Z"}]}`,
		"no time":       `{"reports": [{"address": "10.0.0.2", "port": 67, "state": "down"}]}`,
		"bad time":      `{"reports": [{"address": "10.0.0.2", "port": 67, "state": "down", "observed_at": "yesterday"}]}`,
		"oversize":      `{"reports": [{"address": "` + strings.Repeat("a", 1<<20) + `"}]}`,
	} {
		rec := f.do(http.MethodPost, body, testToken)
		assert.Equal(t, http.StatusBadRequest, rec.Code, name)
	}
}

func TestHealthGetListsEntries(t *testing.T) {
	f := newHealthFixture(t)
	f.state.Report(rep("10.0.0.1", 67, true, t0))
	f.state.Report(rep("10.0.0.2", 67, false, t0))

	rec := f.do(http.MethodGet, "", testToken)
	require.Equal(t, http.StatusOK, rec.Code)
	var got struct {
		Backends []struct {
			Address string `json:"address"`
			Port    int    `json:"port"`
			State   string `json:"state"`
		} `json:"backends"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got.Backends, 2)
	assert.Equal(t, "10.0.0.1", got.Backends[0].Address)
	assert.Equal(t, "up", got.Backends[0].State)
	assert.Equal(t, "down", got.Backends[1].State)
	assert.NotContains(t, rec.Body.String(), `"source"`)
}

func TestBackendUpGauge(t *testing.T) {
	f := newHealthFixture(t)
	f.state.Report(rep("10.0.0.2", 67, false, t0))
	f.state.Report(rep("10.0.0.3", 67, true, t0))
	err := testutil.GatherAndCompare(f.reg, strings.NewReader(`
# HELP dhcplb_backend_up 1 if the backend is up, 0 if marked down, for every backend the health platform has reported on.
# TYPE dhcplb_backend_up gauge
dhcplb_backend_up{backend="10.0.0.2:67",family="4",relay_id="relay1"} 0
dhcplb_backend_up{backend="10.0.0.3:67",family="4",relay_id="relay1"} 1
`), "dhcplb_backend_up")
	require.NoError(t, err)
}

func TestHealthMetricsNilIsInert(t *testing.T) {
	var m *HealthMetrics
	m.observe(ReportApplied, 1)
	m.stateFileError("save")
}

func TestHealthPostFlipSavesState(t *testing.T) {
	f := newHealthFixture(t)
	rec := f.do(http.MethodPost, `{"reports": [
		{"address": "10.0.0.2", "port": 67, "state": "down", "observed_at": "2026-10-07T10:00:00Z"}]}`, testToken)
	require.Equal(t, http.StatusOK, rec.Code)
	loaded := NewBackendState()
	f.file.Load(loaded)
	assert.False(t, loaded.Up(testBackend("10.0.0.2", 67)))
}

func TestHealthPostNoFlipDoesNotSave(t *testing.T) {
	f := newHealthFixture(t)
	// Up for an unknown backend is not a flip, and neither is a refreshed up.
	for _, at := range []string{"2026-10-07T10:00:00Z", "2026-10-07T10:00:10Z"} {
		rec := f.do(http.MethodPost, `{"reports": [
			{"address": "10.0.0.2", "port": 67, "state": "up", "observed_at": "`+at+`"}]}`, testToken)
		require.Equal(t, http.StatusOK, rec.Code)
	}
	_, err := os.Stat(f.path)
	assert.ErrorIs(t, err, os.ErrNotExist, "no flip, so no file")
}

func TestHealthPostSaveFailureStillApplies(t *testing.T) {
	reg := prometheus.NewRegistry()
	state := NewBackendState()
	m := NewHealthMetrics(reg, "relay1", 4, state)
	file := NewHealthStateFile(filepath.Join(t.TempDir(), "missing-dir", "health.json"), m)
	h := NewHealthHandler(state, 4, testToken, m, file, nil)
	req := httptest.NewRequest(http.MethodPost, "/v1/backends/health", strings.NewReader(`{"reports": [
		{"address": "10.0.0.2", "port": 67, "state": "down", "observed_at": "2026-10-07T10:00:00Z"}]}`))
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.False(t, state.Up(testBackend("10.0.0.2", 67)))
	assert.Equal(t, 1.0, testutil.ToFloat64(m.stateFile.WithLabelValues("save")))
}

// A failed save leaves the file behind memory. The next applied report must
// retry the save even if it flips nothing, or the mark is lost on a restart
// that happens before the next real flip.
func TestHealthPostRetriesAfterFailedSave(t *testing.T) {
	reg := prometheus.NewRegistry()
	state := NewBackendState()
	m := NewHealthMetrics(reg, "relay1", 4, state)
	dir := filepath.Join(t.TempDir(), "state")
	path := filepath.Join(dir, "health.json")
	h := NewHealthHandler(state, 4, testToken, m, NewHealthStateFile(path, m), nil)
	post := func(at string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/backends/health", strings.NewReader(`{"reports": [
			{"address": "10.0.0.2", "port": 67, "state": "down", "observed_at": "`+at+`"}]}`))
		req.Header.Set("Authorization", "Bearer "+testToken)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	require.Equal(t, http.StatusOK, post("2026-10-07T10:00:00Z")) // flip; save fails: no directory
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.Equal(t, http.StatusOK, post("2026-10-07T10:00:10Z")) // no flip, but the file is behind

	loaded := NewBackendState()
	NewHealthStateFile(path, nil).Load(loaded)
	assert.False(t, loaded.Up(testBackend("10.0.0.2", 67)), "the retried save must have written the mark")
}
