/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"
)

const (
	healthPath = "/v1/backends/health"
	// statusPath serves the backend status, the one route needing no token.
	statusPath = "/v1/status"
	// maxHealthBody bounds a POST; a batch is a few hundred bytes per backend.
	maxHealthBody = 1 << 20
)

type healthReportJSON struct {
	Address    string    `json:"address"`
	Port       int       `json:"port"`
	State      string    `json:"state"`
	ObservedAt time.Time `json:"observed_at"`
}

type healthBatchJSON struct {
	Reports []healthReportJSON `json:"reports"`
}

type healthResultJSON struct {
	Applied int `json:"applied"`
	Stale   int `json:"stale"`
	Ignored int `json:"ignored"`
}

type healthEntryJSON struct {
	Address    string    `json:"address"`
	Port       int       `json:"port"`
	State      string    `json:"state"`
	ObservedAt time.Time `json:"observed_at"`
}

type healthListJSON struct {
	Backends []healthEntryJSON `json:"backends"`
}

type healthAPI struct {
	state   *BackendState
	family  int
	auth    []byte // the whole expected Authorization header; nil refuses everyone
	metrics *HealthMetrics
	file    *HealthStateFile
}

// NewHealthHandler serves the health platform's endpoint on /v1/backends/health:
// POST a batch of reports, GET every entry held. Those requests need
// "Authorization: Bearer <token>"; an empty token refuses every one of them.
// file, if not nil, is saved whenever a POST flips a backend's up/down state.
//
// GET /v1/status is the exception: it serves status's BackendStatus with no
// token, so an anycast health check on the same host can read it without
// holding the DHCPLB secret. It is read-only and the listener is loopback. A
// nil status, or one with no config yet, answers 503.
func NewHealthHandler(
	state *BackendState, family int, token string, metrics *HealthMetrics, file *HealthStateFile,
	status *StatusView,
) http.Handler {
	api := &healthAPI{state: state, family: family, metrics: metrics, file: file}
	if token != "" {
		api.auth = []byte("Bearer " + token)
	}
	guarded := http.NewServeMux()
	guarded.HandleFunc("POST "+healthPath, api.post)
	guarded.HandleFunc("GET "+healthPath, api.get)
	mux := http.NewServeMux()
	// No method in the pattern: with "GET /v1/status", any other method would
	// fall through to the guarded catch-all and read 401 instead of 405.
	mux.HandleFunc(statusPath, statusHandler(status))
	mux.Handle("/", api.authorize(guarded))
	return mux
}

// statusHandler serves the backend status as JSON, or 503 when it cannot be
// computed -- which a reader must treat as "no answer", never as healthy.
func statusHandler(status *StatusView) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if status == nil {
			http.Error(w, "status unavailable: no status view", http.StatusServiceUnavailable)
			return
		}
		st, err := status.Status()
		if err != nil {
			http.Error(w, "status unavailable: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, st)
	}
}

// authorize compares the header in constant time, so response timing does not
// reveal how much of a guessed token was right.
func (a *healthAPI) authorize(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if a.auth == nil || subtle.ConstantTimeCompare(got, a.auth) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// post validates the whole batch before applying any of it, so a bad report
// never leaves the state half-updated.
func (a *healthAPI) post(w http.ResponseWriter, r *http.Request) {
	reports, err := decodeHealthBatch(w, r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var res healthResultJSON
	flipped := false
	for _, hr := range reports {
		if ipFamily(hr.Address) != a.family {
			res.Ignored++
			continue
		}
		result, flip := a.state.Report(hr)
		if result == ReportApplied {
			res.Applied++
		} else {
			res.Stale++
		}
		flipped = flipped || flip
	}
	// Saved on a flip: the sidecar reports on flips, and a refreshed
	// observed_at with the same state changes nothing worth surviving a restart.
	// Also saved while the file is behind after a failed save, so an applied
	// report retries rather than waiting for the next real flip. A failed save
	// is logged and counted inside Save; the reports are applied in memory
	// either way, so the POST still succeeds.
	if a.file != nil && (flipped || (res.Applied > 0 && a.file.Dirty())) {
		_ = a.file.Save(a.state)
	}
	a.metrics.observe(ReportApplied, res.Applied)
	a.metrics.observe(ReportStale, res.Stale)
	a.metrics.observe(ReportIgnored, res.Ignored)
	writeJSON(w, res)
}

func (a *healthAPI) get(w http.ResponseWriter, _ *http.Request) {
	list := healthListJSON{Backends: []healthEntryJSON{}}
	for _, e := range a.state.Entries() {
		list.Backends = append(list.Backends, entryJSON(e))
	}
	writeJSON(w, list)
}

// entryJSON renders one entry for the GET and the state file.
func entryJSON(e BackendHealth) healthEntryJSON {
	state := "down"
	if e.Up {
		state = "up"
	}
	return healthEntryJSON{Address: e.Address, Port: e.Port, State: state, ObservedAt: e.ObservedAt}
}

func decodeHealthBatch(w http.ResponseWriter, r *http.Request) ([]HealthReport, error) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxHealthBody))
	dec.DisallowUnknownFields()
	var batch healthBatchJSON
	if err := dec.Decode(&batch); err != nil {
		return nil, fmt.Errorf("invalid request body: %w", err)
	}
	if dec.More() {
		return nil, errors.New("invalid request body: trailing data after the batch")
	}
	out := make([]HealthReport, 0, len(batch.Reports))
	for i, in := range batch.Reports {
		hr, err := in.report()
		if err != nil {
			return nil, fmt.Errorf("report %d: %w", i, err)
		}
		out = append(out, hr)
	}
	return out, nil
}

func (in healthReportJSON) report() (HealthReport, error) {
	addr, err := netip.ParseAddr(in.Address)
	if err != nil {
		return HealthReport{}, fmt.Errorf("address %q: %w", in.Address, err)
	}
	if addr.Zone() != "" {
		return HealthReport{}, fmt.Errorf("address %q: zones are not allowed", in.Address)
	}
	if in.Port < 1 || in.Port > 65535 {
		return HealthReport{}, fmt.Errorf("port %d is not between 1 and 65535", in.Port)
	}
	var up bool
	switch in.State {
	case "up":
		up = true
	case "down":
	default:
		return HealthReport{}, fmt.Errorf("state %q is not \"up\" or \"down\"", in.State)
	}
	if in.ObservedAt.IsZero() {
		return HealthReport{}, errors.New("observed_at is required")
	}
	return HealthReport{
		Address:    net.IP(addr.Unmap().AsSlice()),
		Port:       in.Port,
		Up:         up,
		ObservedAt: in.ObservedAt,
	}, nil
}

// ipFamily returns 4 or 6.
func ipFamily(ip net.IP) int {
	if ip.To4() != nil {
		return 4
	}
	return 6
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
