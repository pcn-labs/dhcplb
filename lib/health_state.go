/**
 * Copyright (c) Facebook, Inc. and its affiliates.
 *
 * This source code is licensed under the MIT license found in the
 * LICENSE file in the root directory of this source tree.
 */

package dhcplb

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/golang/glog"
)

// healthStateFormat is the state file's layout version. A file with any other
// version is treated as unusable rather than guessed at.
const healthStateFormat = 1

type healthStateJSON struct {
	FormatVersion int               `json:"format_version"`
	WrittenAt     time.Time         `json:"written_at"`
	Backends      []healthEntryJSON `json:"backends"`
}

// HealthStateFile persists BackendState so health marks survive a restart:
// the sidecar reports only when a verdict flips, so it will not re-send a mark
// the relay forgot.
type HealthStateFile struct {
	path    string
	metrics *HealthMetrics
	mu      sync.Mutex
	// dirty is set while the file is behind memory because the last save
	// failed, so the next applied report retries even without a flip.
	dirty bool
}

// NewHealthStateFile returns the state file at path.
func NewHealthStateFile(path string, metrics *HealthMetrics) *HealthStateFile {
	return &HealthStateFile{path: path, metrics: metrics}
}

// Load restores state from the file. A missing file is a first start. A file
// that cannot be read or parsed is logged and counted, and the relay starts
// with no marks -- every backend up -- rather than refusing to serve DHCP.
func (f *HealthStateFile) Load(state *BackendState) {
	entries, err := f.read()
	if errors.Is(err, fs.ErrNotExist) {
		glog.Infof("No backend health state at %s; starting with every backend up", f.path)
		return
	}
	if err != nil {
		glog.Errorf("Ignoring unusable backend health state %s, starting with every backend up: %s", f.path, err)
		f.metrics.stateFileError("load")
		return
	}
	state.Restore(entries)
	glog.Infof("Restored %d backend health mark(s) from %s", len(entries), f.path)
}

func (f *HealthStateFile) read() ([]BackendHealth, error) {
	body, err := os.ReadFile(f.path)
	if err != nil {
		return nil, err
	}
	var file healthStateJSON
	if err := json.Unmarshal(body, &file); err != nil {
		return nil, fmt.Errorf("malformed: %w", err)
	}
	if file.FormatVersion != healthStateFormat {
		return nil, fmt.Errorf("format %d, want %d", file.FormatVersion, healthStateFormat)
	}
	out := make([]BackendHealth, 0, len(file.Backends))
	for i, e := range file.Backends {
		addr, err := netip.ParseAddr(e.Address)
		if err != nil {
			return nil, fmt.Errorf("entry %d: address %q: %w", i, e.Address, err)
		}
		if e.State != "up" && e.State != "down" {
			return nil, fmt.Errorf("entry %d: state %q", i, e.State)
		}
		out = append(out, BackendHealth{
			Address: addr.Unmap().String(), Port: e.Port, Up: e.State == "up", ObservedAt: e.ObservedAt,
		})
	}
	return out, nil
}

// Save writes the whole state atomically: a temporary file in the same
// directory, fsync, rename. Saves are serialised and read the state inside the
// lock, so concurrent saves always leave the latest state on disk. A failure is
// logged and counted, and marks the file dirty; the in-memory state stays
// authoritative.
func (f *HealthStateFile) Save(state *BackendState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.write(state.Entries()); err != nil {
		glog.Errorf("Failed to save backend health state to %s: %s", f.path, err)
		f.metrics.stateFileError("save")
		f.dirty = true
		return err
	}
	f.dirty = false
	return nil
}

// Dirty reports whether the file is behind memory because a save failed.
func (f *HealthStateFile) Dirty() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dirty
}

func (f *HealthStateFile) write(entries []BackendHealth) error {
	file := healthStateJSON{FormatVersion: healthStateFormat, WrittenAt: time.Now().UTC()}
	for _, e := range entries {
		file.Backends = append(file.Backends, entryJSON(e))
	}
	body, err := json.Marshal(file)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.path), filepath.Base(f.path)+".tmp*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }() // a no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(body); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, f.path)
}

// CheckWritable proves a save can succeed by creating and removing a temporary
// file beside the state file. Run at startup: a missing or read-only directory
// would otherwise disable persistence silently until the first flip failed.
func (f *HealthStateFile) CheckWritable() error {
	tmp, err := os.CreateTemp(filepath.Dir(f.path), filepath.Base(f.path)+".probe*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_ = tmp.Close()
	return os.Remove(name)
}
