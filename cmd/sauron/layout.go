package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
)

// The overview layout (order of summary tiles and plug tiles) is saved on the
// server so every browser shows the same arrangement. Machine-card order uses
// the node list itself (POST /api/nodes/order), which also orders the tabs.

type layoutStore struct {
	path string
	mu   sync.Mutex
}

type overviewLayout struct {
	Summary []string `json:"summary"`
	Plugs   []string `json:"plugs"`
}

func newLayoutStore(dataDir string) *layoutStore {
	return &layoutStore{path: filepath.Join(dataDir, "layout.json")}
}

func (l *layoutStore) handleGet(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var lay overviewLayout
	if b, err := os.ReadFile(l.path); err == nil {
		json.Unmarshal(b, &lay)
	}
	writeJSON(w, 200, lay)
}

func (l *layoutStore) handlePut(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	var lay overviewLayout
	if err != nil || json.Unmarshal(b, &lay) != nil || len(lay.Summary) > 64 || len(lay.Plugs) > 256 {
		writeJSON(w, 400, map[string]string{"error": "bad layout"})
		return
	}
	out, _ := json.MarshalIndent(lay, "", "  ")
	l.mu.Lock()
	defer l.mu.Unlock()
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	os.Rename(tmp, l.path)
	writeJSON(w, 200, lay)
}
