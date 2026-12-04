package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Tapo smart plugs (P110 / P115 / P110M …) read locally over KLAP.
//
// The plug authenticates requests with the owner's Tapo account. We never
// store the password: only the derived KLAP auth hash (the value the protocol
// actually needs) is saved, in DATA_DIR/tapo.json with mode 0600.

type Plug struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Host   string `json:"host"`   // IP or hostname on the LAN
	NodeID string `json:"nodeId"` // Nazgul whose wall power this is ("" = standalone)
}

type plugConfig struct {
	Email    string `json:"email,omitempty"`
	AuthHash string `json:"authHash,omitempty"` // hex sha256(sha1(email)+sha1(password))
	// Same with the email trimmed+lowercased; the plug may have it stored either way.
	AuthHashLower string `json:"authHashLower,omitempty"`
	Plugs         []Plug `json:"plugs"`
}

type PlugReading struct {
	Online  bool     `json:"online"`
	Error   string   `json:"error,omitempty"`
	PowerW  *float64 `json:"powerW,omitempty"`
	TodayWh *float64 `json:"todayWh,omitempty"`
	MonthWh *float64 `json:"monthWh,omitempty"`
	On      *bool    `json:"on,omitempty"`
	Model   string   `json:"model,omitempty"`
	Nick    string   `json:"nickname,omitempty"`
	Updated int64    `json:"updated,omitempty"`
}

// PlugPoint is one power sample (W) for a plug's history graph.
type PlugPoint struct {
	T int64   `json:"t"`
	W float64 `json:"w"`
}

type plugMgr struct {
	path       string
	interval   func() time.Duration
	historyMin int
	hist       map[string][]PlugPoint

	mu       sync.Mutex
	cfg      plugConfig
	readings map[string]PlugReading
	cancels  map[string]context.CancelFunc
}

func newPlugMgr(dataDir string, interval func() time.Duration, historyMin int) *plugMgr {
	m := &plugMgr{path: filepath.Join(dataDir, "tapo.json"), interval: interval, historyMin: historyMin, hist: map[string][]PlugPoint{},
		readings: map[string]PlugReading{}, cancels: map[string]context.CancelFunc{}}
	if b, err := os.ReadFile(m.path); err == nil {
		if err := json.Unmarshal(b, &m.cfg); err != nil {
			log.Printf("tapo.json: %v", err)
		}
	}
	for _, p := range m.cfg.Plugs {
		m.startLocked(p)
	}
	return m
}

func (m *plugMgr) saveLocked() error {
	b, _ := json.MarshalIndent(m.cfg, "", "  ")
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

// authHashes returns the candidate credential hashes and a key identifying them.
func (m *plugMgr) authHashes() ([][]byte, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out [][]byte
	for _, s := range []string{m.cfg.AuthHash, m.cfg.AuthHashLower} {
		if h, err := hex.DecodeString(s); err == nil && len(h) > 0 {
			out = append(out, h)
		}
	}
	return out, m.cfg.AuthHash + m.cfg.AuthHashLower
}

// startLocked launches the poller for one plug (m.mu must be held).
func (m *plugMgr) startLocked(p Plug) {
	if c := m.cancels[p.ID]; c != nil {
		c()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancels[p.ID] = cancel
	go m.run(ctx, p)
}

func (m *plugMgr) run(ctx context.Context, p Plug) {
	var cl *klapClient
	var clKey string
	for {
		r := PlugReading{Updated: time.Now().UnixMilli()}
		hashes, key := m.authHashes()
		if len(hashes) == 0 {
			r.Error = "Add your Tapo account in Settings → Power plugs."
		} else {
			if cl == nil || clKey != key {
				cl = newKlapClient(p.Host, hashes...)
				clKey = key
			}
			r = readPlug(ctx, cl)
		}
		if ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		m.readings[p.ID] = r
		if r.Online && r.PowerW != nil {
			h := append(m.hist[p.ID], PlugPoint{T: r.Updated, W: *r.PowerW})
			cut := r.Updated - int64(m.historyMin)*60_000
			i := 0
			for i < len(h) && h[i].T < cut {
				i++
			}
			if i > 0 && i > len(h)/8 {
				h = append(make([]PlugPoint, 0, len(h)), h[i:]...)
			}
			m.hist[p.ID] = h
		}
		m.mu.Unlock()

		// Plugs refresh their own power reading about once a second; don't hammer them.
		wait := m.interval()
		if wait < 2*time.Second {
			wait = 2 * time.Second
		}
		if !r.Online {
			wait = 15 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func readPlug(ctx context.Context, cl *klapClient) PlugReading {
	r := PlugReading{Updated: time.Now().UnixMilli()}
	var e struct {
		CurrentPower *float64 `json:"current_power"` // milliwatts
		TodayEnergy  *float64 `json:"today_energy"`  // Wh
		MonthEnergy  *float64 `json:"month_energy"`  // Wh
	}
	if err := cl.call(ctx, "get_energy_usage", &e); err != nil {
		r.Error = err.Error()
		return r
	}
	r.Online = true
	if e.CurrentPower != nil {
		w := *e.CurrentPower / 1000
		r.PowerW = &w
	}
	r.TodayWh, r.MonthWh = e.TodayEnergy, e.MonthEnergy

	// Device info changes rarely; fetch it alongside but don't fail on it.
	var info struct {
		DeviceOn *bool  `json:"device_on"`
		Model    string `json:"model"`
		Nickname string `json:"nickname"` // base64
	}
	if cl.call(ctx, "get_device_info", &info) == nil {
		r.On, r.Model = info.DeviceOn, info.Model
		if b, err := base64.StdEncoding.DecodeString(info.Nickname); err == nil {
			r.Nick = string(b)
		}
	}
	return r
}

// ---- queries used by the rest of Sauron ----

type plugView struct {
	Plug
	PlugReading
	Spark []PlugPoint `json:"spark"`
}

func (m *plugMgr) list() []plugView {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]plugView, 0, len(m.cfg.Plugs))
	for _, p := range m.cfg.Plugs {
		out = append(out, plugView{p, m.readings[p.ID], sparklineOf(m.hist[p.ID], func(x PlugPoint) int64 { return x.T }, 3*60_000, 90)})
	}
	return out
}

// wallPower sums the live readings of every plug linked to a node.
func (m *plugMgr) wallPower(nodeID string) *float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var sum float64
	found := false
	for _, p := range m.cfg.Plugs {
		if p.NodeID != nodeID {
			continue
		}
		if r := m.readings[p.ID]; r.Online && r.PowerW != nil {
			sum += *r.PowerW
			found = true
		}
	}
	if !found {
		return nil
	}
	return &sum
}

// ---- HTTP handlers ----

func (m *plugMgr) handleList(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	email := m.cfg.Email
	configured := m.cfg.AuthHash != ""
	m.mu.Unlock()
	writeJSON(w, 200, map[string]any{"configured": configured, "email": email, "plugs": m.list()})
}

func (m *plugMgr) handleAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Remove   bool   `json:"remove"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil {
		writeJSON(w, 400, map[string]string{"error": "bad request"})
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if req.Remove {
		m.cfg.Email, m.cfg.AuthHash, m.cfg.AuthHashLower = "", "", ""
	} else {
		email := strings.TrimSpace(req.Email)
		if email == "" || req.Password == "" {
			writeJSON(w, 400, map[string]string{"error": "Tapo email and password are required."})
			return
		}
		m.cfg.Email = email
		m.cfg.AuthHash = hex.EncodeToString(klapAuthHash(email, req.Password))
		m.cfg.AuthHashLower = ""
		if low := strings.ToLower(email); low != email {
			m.cfg.AuthHashLower = hex.EncodeToString(klapAuthHash(low, req.Password))
		}
	}
	if err := m.saveLocked(); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	for _, p := range m.cfg.Plugs { // reconnect with the new credentials now
		m.startLocked(p)
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func validHost(h string) (string, error) {
	h = strings.TrimSpace(h)
	h = strings.TrimPrefix(strings.TrimPrefix(h, "http://"), "https://")
	h = strings.TrimRight(h, "/")
	if h == "" || strings.ContainsAny(h, " /?#@") {
		return "", fmt.Errorf("Enter the plug's IP address, e.g. 192.0.2.10")
	}
	// A port is kept if given (Tapo plugs use 80, which is the default).
	if host, port, err := net.SplitHostPort(h); err == nil && (host == "" || port == "") {
		return "", fmt.Errorf("Enter the plug's IP address, e.g. 192.0.2.10")
	}
	return h, nil
}

func (m *plugMgr) handleAdd(w http.ResponseWriter, r *http.Request) {
	var p Plug
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&p) != nil {
		writeJSON(w, 400, map[string]string{"error": "bad request"})
		return
	}
	host, err := validHost(p.Host)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	p.ID, p.Host, p.Name = newID(), host, strings.TrimSpace(p.Name)
	if p.Name == "" {
		p.Name = host
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg.Plugs = append(m.cfg.Plugs, p)
	if err := m.saveLocked(); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	m.startLocked(p)
	writeJSON(w, 201, p)
}

func (m *plugMgr) handleUpdate(w http.ResponseWriter, r *http.Request) {
	var req Plug
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil {
		writeJSON(w, 400, map[string]string{"error": "bad request"})
		return
	}
	id := r.PathValue("id")
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, p := range m.cfg.Plugs {
		if p.ID != id {
			continue
		}
		if n := strings.TrimSpace(req.Name); n != "" {
			p.Name = n
		}
		if req.Host != "" {
			h, err := validHost(req.Host)
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			p.Host = h
		}
		p.NodeID = req.NodeID
		m.cfg.Plugs[i] = p
		if err := m.saveLocked(); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		m.startLocked(p)
		writeJSON(w, 200, p)
		return
	}
	writeJSON(w, 404, map[string]string{"error": "not found"})
}

func (m *plugMgr) handleDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, p := range m.cfg.Plugs {
		if p.ID == id {
			if c := m.cancels[id]; c != nil {
				c()
				delete(m.cancels, id)
			}
			delete(m.readings, id)
			delete(m.hist, id)
			m.cfg.Plugs = append(m.cfg.Plugs[:i], m.cfg.Plugs[i+1:]...)
			m.saveLocked()
			writeJSON(w, 200, map[string]bool{"ok": true})
			return
		}
	}
	writeJSON(w, 404, map[string]string{"error": "not found"})
}
