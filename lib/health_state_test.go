/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func stateFileFixture(t *testing.T) (*HealthStateFile, *HealthMetrics, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "health.json")
	m := NewHealthMetrics(prometheus.NewRegistry(), "relay1", 4, nil)
	return NewHealthStateFile(path, m), m, path
}

func TestHealthStateRoundTrip(t *testing.T) {
	f, _, path := stateFileFixture(t)
	saved := NewBackendState()
	saved.Report(rep("10.0.0.1", 67, false, t0))
	saved.Report(rep("10.0.0.2", 67, true, t0))
	require.NoError(t, f.Save(saved))

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	loaded := NewBackendState()
	f.Load(loaded)
	assert.Equal(t, saved.Entries(), loaded.Entries())
	assert.False(t, loaded.Up(testBackend("10.0.0.1", 67)))
}

func TestHealthStateSaveLeavesNoTempFiles(t *testing.T) {
	f, _, path := stateFileFixture(t)
	state := NewBackendState()
	state.Report(rep("10.0.0.1", 67, false, t0))
	require.NoError(t, f.Save(state))
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "health.json", entries[0].Name())
}

func TestHealthStateLoadMissingIsCleanStart(t *testing.T) {
	f, m, _ := stateFileFixture(t)
	state := NewBackendState()
	f.Load(state)
	assert.Empty(t, state.Entries())
	assert.Equal(t, 0.0, testutil.ToFloat64(m.stateFile.WithLabelValues("load")))
}

func TestHealthStateLoadCorruptStartsEmpty(t *testing.T) {
	for name, body := range map[string]string{
		"not json":      `{"backends": [`,
		"wrong version": `{"format_version": 99, "backends": []}`,
		"bad entry":     `{"format_version": 1, "backends": [{"address": "nope", "port": 67, "state": "down", "observed_at": "2026-10-07T10:00:00Z"}]}`,
	} {
		f, m, path := stateFileFixture(t)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		state := NewBackendState()
		f.Load(state)
		assert.Empty(t, state.Entries(), name)
		assert.Equal(t, 1.0, testutil.ToFloat64(m.stateFile.WithLabelValues("load")), name)
	}
}

func TestHealthStateLoadUnreadableStartsEmpty(t *testing.T) {
	f, m, path := stateFileFixture(t)
	require.NoError(t, os.Mkdir(path, 0o700)) // a directory where the file should be
	state := NewBackendState()
	f.Load(state)
	assert.Empty(t, state.Entries())
	assert.Equal(t, 1.0, testutil.ToFloat64(m.stateFile.WithLabelValues("load")))
}

func TestHealthStateSaveFailureIsCounted(t *testing.T) {
	m := NewHealthMetrics(prometheus.NewRegistry(), "relay1", 4, nil)
	f := NewHealthStateFile(filepath.Join(t.TempDir(), "missing-dir", "health.json"), m)
	require.Error(t, f.Save(NewBackendState()))
	assert.Equal(t, 1.0, testutil.ToFloat64(m.stateFile.WithLabelValues("save")))
}

// Saves are serialised and read the state inside the lock, so the file always
// ends at the state after the last save, never an older snapshot written last.
func TestHealthStateConcurrentSavesEndAtLatest(t *testing.T) {
	f, _, _ := stateFileFixture(t)
	state := NewBackendState()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			state.Report(rep(fmt.Sprintf("10.0.1.%d", i), 67, false, t0.Add(time.Duration(i)*time.Second)))
			assert.NoError(t, f.Save(state))
		}(i)
	}
	wg.Wait()
	loaded := NewBackendState()
	f.Load(loaded)
	assert.Len(t, loaded.Entries(), 50)
}

// A state file whose directory is missing or unwritable would silently disable
// persistence until the first flip failed; startup checks it instead.
func TestHealthStateCheckWritable(t *testing.T) {
	f, _, path := stateFileFixture(t)
	require.NoError(t, f.CheckWritable())
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	assert.Empty(t, entries, "the probe leaves nothing behind")

	missing := NewHealthStateFile(filepath.Join(t.TempDir(), "missing-dir", "health.json"), nil)
	require.Error(t, missing.CheckWritable())
}
