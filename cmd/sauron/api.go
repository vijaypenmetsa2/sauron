package main

import (
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"mordor/internal/model"
)

type apiHandler struct {
	cfg    config
	st     *store
	plugs  *plugMgr
	alerts *alertMgr
}

// ---- overview ----

type gpuSum struct {
	Name     string   `json:"name"`
	Usage    *float64 `json:"usage,omitempty"`
	TempC    *float64 `json:"tempC,omitempty"`
	PowerW   *float64 `json:"powerW,omitempty"`
	MemUsed  *uint64  `json:"memUsed,omitempty"`
	MemTotal *uint64  `json:"memTotal,omitempty"`
}

type nodeSummary struct {
	Node
	Online    bool             `json:"online"`
	LastSeen  int64            `json:"lastSeen"`
	Error     string           `json:"error,omitempty"`
	LatencyMs int64            `json:"latencyMs"`
	Host      *model.Host      `json:"host,omitempty"`
	CPU       *model.CPU       `json:"cpu,omitempty"`
	Memory    *model.Memory    `json:"memory,omitempty"`
	GPUs      []gpuSum         `json:"gpus,omitempty"`
	Disks     []model.Disk     `json:"disks,omitempty"`
	DiskTemps []model.DiskTemp `json:"diskTemps,omitempty"`
	DiskR     float64          `json:"diskR"`
	DiskW     float64          `json:"diskW"`
	Net       model.NetRate    `json:"net"`
	Docker    *[2]int          `json:"docker,omitempty"`  // running, total
	Proxmox   *[2]int          `json:"proxmox,omitempty"` // running, total
	Drives    *[2]int          `json:"drives,omitempty"`  // total, failing
	Spark     []Point          `json:"spark"`
	Version   string           `json:"version,omitempty"` // agent version
}

func (a *apiHandler) overview(w http.ResponseWriter, r *http.Request) {
	out := []nodeSummary{}
	for _, n := range a.st.list() {
		n.mu.RLock()
		s := nodeSummary{Node: n.Node, Online: n.online, LastSeen: n.lastSeen, Error: n.lastErr, LatencyMs: n.latencyMs}
		if st := n.stats; st != nil {
			s.Version = st.Version
			h, c, m := st.Host, st.CPU, st.Memory
			c.PerCore, c.PerCoreFreq = nil, nil
			s.Host, s.CPU, s.Memory = &h, &c, &m
			for _, g := range st.GPUs {
				s.GPUs = append(s.GPUs, gpuSum{g.Name, g.Usage, g.TempC, g.PowerW, g.MemUsed, g.MemTotal})
			}
			s.Disks, s.DiskTemps, s.Net = st.Disks, st.DiskTemps, st.NetTotal
			for _, d := range st.DiskIO {
				s.DiskR += d.ReadBps
				s.DiskW += d.WriteBps
			}
			if st.Docker != nil {
				run := 0
				for _, c := range st.Docker.Containers {
					if c.State == "running" {
						run++
					}
				}
				s.Docker = &[2]int{run, len(st.Docker.Containers)}
			}
			if len(st.Drives) > 0 {
				bad := 0
				for _, d := range st.Drives {
					if d.Health == "FAILED" {
						bad++
					}
				}
				s.Drives = &[2]int{len(st.Drives), bad}
			}
			if st.Proxmox != nil {
				run := 0
				for _, g := range st.Proxmox.Guests {
					if g.Status == "running" {
						run++
					}
				}
				s.Proxmox = &[2]int{run, len(st.Proxmox.Guests)}
			}
		}
		s.Spark = sparkline(n.hist, 3*60_000, 90)
		n.mu.RUnlock()
		out = append(out, s)
	}
	writeJSON(w, 200, out)
}

// sparkline returns up to max evenly spaced points from the last window ms.
func sparkline(h []Point, window int64, max int) []Point {
	return sparklineOf(h, func(p Point) int64 { return p.T }, window, max)
}

// sparklineOf returns up to max evenly spaced samples from the last window ms
// of a time-ordered series.
func sparklineOf[T any](h []T, ts func(T) int64, window int64, max int) []T {
	out := []T{}
	if len(h) == 0 {
		return out
	}
	cut := ts(h[len(h)-1]) - window
	i := len(h) - 1
	for i > 0 && ts(h[i-1]) >= cut {
		i--
	}
	recent := h[i:]
	step := float64(len(recent)) / float64(max)
	if step <= 1 {
		return append(out, recent...)
	}
	for f := 0.0; int(f) < len(recent); f += step {
		out = append(out, recent[int(f)])
	}
	return out
}

// ---- node detail ----

func (a *apiHandler) nodeDetail(w http.ResponseWriter, r *http.Request) {
	n := a.st.get(r.PathValue("id"))
	if n == nil {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	n.mu.RLock()
	defer n.mu.RUnlock()
	hist := []Point{}
	for i := len(n.hist) - 1; i >= 0; i-- { // newest first scan; history is sorted
		if n.hist[i].T <= since {
			hist = append(hist, n.hist[i+1:]...)
			break
		}
		if i == 0 {
			hist = append(hist, n.hist...)
		}
	}
	mm := make(map[string]MinMax, len(n.minmax))
	for k, v := range n.minmax {
		mm[k] = v
	}
	writeJSON(w, 200, map[string]any{
		"node": n.Node, "online": n.online, "lastSeen": n.lastSeen, "error": n.lastErr, "latencyMs": n.latencyMs,
		"stats": n.stats, "history": hist, "minmax": mm, "pollMs": a.st.pollMs.Load(),
	})
}

// ---- management ----

func normalizeAddr(addr string) string {
	addr = strings.TrimSpace(addr)
	addr = strings.TrimPrefix(addr, "http://")
	addr = strings.TrimPrefix(addr, "https://")
	addr = strings.TrimRight(addr, "/")
	if addr == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		if strings.Count(addr, ":") > 1 && !strings.HasPrefix(addr, "[") {
			addr = "[" + addr + "]" // bare IPv6
		}
		addr = addr + ":9877"
	}
	return addr
}

type nodeReq struct {
	Name     string  `json:"name"`
	Address  string  `json:"address"`
	ParentID *string `json:"parentId"` // nil = leave unchanged, "" = not a VM
	VMID     int     `json:"vmid"`
}

func (a *apiHandler) addNode(w http.ResponseWriter, r *http.Request) {
	var req nodeReq
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	addr := normalizeAddr(req.Address)
	if addr == "" {
		writeJSON(w, 400, map[string]string{"error": "address required"})
		return
	}
	if ex := a.st.findByAddress(addr); ex != nil {
		writeJSON(w, 409, map[string]string{"error": "already added as " + ex.Name, "id": ex.ID})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = strings.Split(addr, ":")[0]
	}
	n := a.st.add(name, addr)
	writeJSON(w, 201, n.Node)
}

func (a *apiHandler) updateNode(w http.ResponseWriter, r *http.Request) {
	var req nodeReq
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	n := a.st.update(r.PathValue("id"), strings.TrimSpace(req.Name), normalizeAddr(req.Address))
	if n == nil {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	if req.ParentID != nil {
		if err := a.st.setParent(n.ID, *req.ParentID, req.VMID); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
	}
	n.mu.RLock()
	defer n.mu.RUnlock()
	writeJSON(w, 200, n.Node)
}

func (a *apiHandler) deleteNode(w http.ResponseWriter, r *http.Request) {
	if a.alerts != nil {
		a.alerts.Forget(r.PathValue("id"))
	}
	if !a.st.remove(r.PathValue("id")) {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *apiHandler) reorder(w http.ResponseWriter, r *http.Request) {
	var ids []string
	if json.NewDecoder(r.Body).Decode(&ids) != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	a.st.reorder(ids)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *apiHandler) baseURL(r *http.Request) string {
	if a.cfg.PublicURL != "" {
		return a.cfg.PublicURL
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (a *apiHandler) config(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"token": a.cfg.Token, "url": a.baseURL(r), "version": version, "pollMs": a.st.pollMs.Load(), "historyMin": a.cfg.HistoryMin})
}

func (a *apiHandler) putSettings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PollMs int64 `json:"pollMs"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || req.PollMs <= 0 {
		writeJSON(w, 400, map[string]string{"error": "pollMs required"})
		return
	}
	d := a.st.setInterval(time.Duration(req.PollMs) * time.Millisecond)
	writeJSON(w, 200, map[string]int64{"pollMs": d.Milliseconds()})
}

// ---- public endpoints for the installers ----

func (a *apiHandler) register(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(tok), []byte(a.cfg.Token)) != 1 {
		writeJSON(w, 401, map[string]string{"error": "bad token"})
		return
	}
	var req struct {
		Name string `json:"name"`
		IP   string `json:"ip"`
		Port int    `json:"port"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	ip := strings.TrimSpace(req.IP)
	reported := net.ParseIP(ip) != nil // the agent told us its address (vs. us guessing)
	if !reported {
		ip = clientIP(r)
	}
	if req.Port == 0 {
		req.Port = 9877
	}
	addr := net.JoinHostPort(ip, strconv.Itoa(req.Port))
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = ip
	}
	// Already known at this address: nothing to do (keep the name the user chose).
	if ex := a.st.findByAddress(addr); ex != nil {
		writeJSON(w, 200, map[string]string{"id": ex.ID, "address": addr, "status": "exists"})
		return
	}
	// Same machine name already listed: don't add a duplicate tab. Only move it
	// when the agent reported its own address and the old one isn't working; a
	// guessed source IP can be a Docker gateway, so never trust it to move a node.
	if ex, online := a.st.findByName(name); ex != nil {
		if online || !reported {
			writeJSON(w, 200, map[string]string{"id": ex.ID, "address": ex.Address, "status": "exists"})
			return
		}
		a.st.update(ex.ID, "", addr)
		writeJSON(w, 200, map[string]string{"id": ex.ID, "address": addr, "status": "moved"})
		return
	}
	n := a.st.add(name, addr)
	writeJSON(w, 201, map[string]string{"id": n.ID, "address": addr, "status": "added"})
}

func (a *apiHandler) download(w http.ResponseWriter, r *http.Request) {
	f := r.PathValue("file")
	if !binName.MatchString(f) {
		http.NotFound(w, r)
		return
	}
	p := filepath.Join(a.cfg.BinDir, f)
	if _, err := os.Stat(p); err != nil {
		http.Error(w, "no build for "+f, 404)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename="+f)
	http.ServeFile(w, r, p)
}

func (a *apiHandler) script(w http.ResponseWriter, r *http.Request, name string) {
	b, err := scriptFS.ReadFile("scripts/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s := strings.ReplaceAll(string(b), "{{SAURON_URL}}", a.baseURL(r))
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(s))
}
