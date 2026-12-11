// Package state keeps usage-limit state per harness in state/harness.json.
package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Entry struct {
	BlockedUntil time.Time `json:"blocked-until"`
}

type Harness struct {
	path string
	mu   sync.Mutex
	m    map[string]Entry
}

func Open(path string) *Harness {
	h := &Harness{path: path, m: map[string]Entry{}}
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &h.m)
	}
	return h
}

// BlockedUntil returns when a harness may be used again; ok is false when it
// is usable at now.
func (h *Harness) BlockedUntil(name string, now time.Time) (time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.m[name]
	if !ok || !e.BlockedUntil.After(now) {
		return time.Time{}, false
	}
	return e.BlockedUntil, true
}

func (h *Harness) Block(name string, until time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.m[name] = Entry{BlockedUntil: until}
	b, _ := json.MarshalIndent(h.m, "", "  ")
	if err := os.MkdirAll(filepath.Dir(h.path), 0o755); err != nil {
		return err
	}
	tmp := h.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, h.path)
}

// Snapshot returns a copy for the status command.
func (h *Harness) Snapshot() map[string]Entry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]Entry{}
	for k, v := range h.m {
		out[k] = v
	}
	return out
}
