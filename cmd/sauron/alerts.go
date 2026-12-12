package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"mordor/internal/model"
)

// Rule-based alerts: Sauron checks every reading against fixed limits and
// emails you when something crosses one (and again when it recovers).
// No AI involved — these are yes/no checks.

// Scenario kinds, in the order they appear in the email.
const (
	kCPUTemp  = "cpu-temp"
	kGPUTemp  = "gpu-temp"
	kSSDTemp  = "ssd-temp"
	kHDDTemp  = "hdd-temp"
	kFailed   = "drive-failed"
	kSectors  = "bad-sectors"
	kMedia    = "media-errors"
	kWear     = "ssd-wear"
	kOffline  = "offline"
	confirmN  = 2 // readings in a row before a temperature alert fires
	hysteresC = 3 // a temperature alert clears once it's this far below the limit
)

var scenarioOrder = []string{kCPUTemp, kGPUTemp, kSSDTemp, kHDDTemp, kFailed, kSectors, kMedia, kWear, kOffline}

// AlertConfig is saved in DATA_DIR/alerts.json (0600: it holds the SMTP password).
type AlertConfig struct {
	EmailEnabled bool   `json:"emailEnabled"`
	SMTPHost     string `json:"smtpHost"`
	SMTPPort     int    `json:"smtpPort"`
	SMTPSecurity string `json:"smtpSecurity"` // starttls | tls | none
	SMTPUser     string `json:"smtpUser"`
	SMTPPass     string `json:"smtpPass,omitempty"`
	From         string `json:"from"`
	To           string `json:"to"` // comma-separated

	CPUTempC   float64 `json:"cpuTempC"` // 0 = check off
	GPUTempC   float64 `json:"gpuTempC"`
	SSDTempC   float64 `json:"ssdTempC"`
	HDDTempC   float64 `json:"hddTempC"`
	WearPct    float64 `json:"wearPct"`
	OfflineMin int     `json:"offlineMin"`
	DriveCheck bool    `json:"driveCheck"` // failed health, bad sectors, media errors
}

func defaultAlertConfig() AlertConfig {
	return AlertConfig{SMTPPort: 587, SMTPSecurity: "starttls",
		CPUTempC: 85, GPUTempC: 85, SSDTempC: 50, HDDTempC: 40, WearPct: 90, OfflineMin: 10, DriveCheck: true}
}

// Alert is one condition on one machine/part.
type Alert struct {
	Key      string  `json:"key"`
	Kind     string  `json:"kind"`
	NodeID   string  `json:"nodeId"`
	Node     string  `json:"node"`
	Subject  string  `json:"subject"` // e.g. "sda (WDC WD140EDGZ)" or "GPU 0"
	Detail   string  `json:"detail"`  // the line shown in the email/dashboard
	Value    float64 `json:"value"`
	Limit    float64 `json:"limit"`
	Since    int64   `json:"since"`
	Resolved bool    `json:"resolved,omitempty"`
	Acked    bool    `json:"acked,omitempty"` // "It's all good": hidden until it clears or gets worse
	At       int64   `json:"at"`
}

type alertState struct {
	Active  map[string]Alert  `json:"active"`
	Counter map[string]uint64 `json:"counter"` // last emailed bad-sector / media-error count per drive
	History []Alert           `json:"history"` // newest first, capped
}

type alertMgr struct {
	cfgPath, statePath, publicURL string

	mu      sync.Mutex
	cfg     AlertConfig
	st      alertState
	streak  map[string]int
	pending []Alert
	lastErr string
	lastOK  int64

	send func(cfg AlertConfig, subject, body string) error // swappable in tests
}

func newAlertMgr(dataDir, publicURL string) *alertMgr {
	a := &alertMgr{cfgPath: filepath.Join(dataDir, "alerts.json"), statePath: filepath.Join(dataDir, "alert-state.json"),
		publicURL: publicURL, cfg: defaultAlertConfig(), streak: map[string]int{}, send: sendMail,
		st: alertState{Active: map[string]Alert{}, Counter: map[string]uint64{}}}
	if b, err := os.ReadFile(a.cfgPath); err == nil {
		json.Unmarshal(b, &a.cfg)
	}
	if b, err := os.ReadFile(a.statePath); err == nil {
		json.Unmarshal(b, &a.st)
		if a.st.Active == nil {
			a.st.Active = map[string]Alert{}
		}
		if a.st.Counter == nil {
			a.st.Counter = map[string]uint64{}
		}
	}
	return a
}

func writeFile0600(path string, v any) error {
	b, _ := json.MarshalIndent(v, "", "  ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (a *alertMgr) saveStateLocked() {
	if err := writeFile0600(a.statePath, a.st); err != nil {
		log.Printf("alert state: %v", err)
	}
}

// ---- evaluation ----

// cond is what one check found on this reading.
type cond struct {
	key, kind, subject, detail string
	value, limit               float64
	firing                     bool // over the limit now
	clear                      bool // safely back to normal (temperatures use hysteresis)
	immediate                  bool // fire on the first reading (drive health, offline)
}

func (a *alertMgr) apply(nodeID, node string, conds []cond, seen map[string]bool) {
	now := time.Now().UnixMilli()
	changed := false
	for _, c := range conds {
		seen[c.key] = true
		cur, active := a.st.Active[c.key]
		switch {
		case c.firing && !active:
			a.streak[c.key]++
			if !c.immediate && a.streak[c.key] < confirmN {
				continue
			}
			al := Alert{Key: c.key, Kind: c.kind, NodeID: nodeID, Node: node, Subject: c.subject, Detail: c.detail,
				Value: c.value, Limit: c.limit, Since: now, At: now}
			a.st.Active[c.key] = al
			a.queueLocked(al)
			changed = true
		case c.firing && active:
			cur.Value, cur.Detail, cur.Node = math.Max(cur.Value, c.value), c.detail, node
			a.st.Active[c.key] = cur
		case !c.firing:
			a.streak[c.key] = 0
			if active && c.clear {
				delete(a.st.Active, c.key)
				cur.Resolved, cur.At, cur.Detail = true, now, c.detail
				if cur.Acked {
					a.recordLocked(cur) // already marked all good: no "resolved" email
				} else {
					a.queueLocked(cur)
				}
				changed = true
			}
		}
	}
	if changed {
		a.saveStateLocked()
	}
}

func (a *alertMgr) queueLocked(al Alert) {
	a.pending = append(a.pending, al)
	a.recordLocked(al)
}

func (a *alertMgr) recordLocked(al Alert) {
	a.st.History = append([]Alert{al}, a.st.History...)
	if len(a.st.History) > 200 {
		a.st.History = a.st.History[:200]
	}
}

func isSSD(name, kind string) bool {
	if kind != "" {
		return kind == "SSD" || kind == "NVMe"
	}
	l := strings.ToLower(name)
	return strings.HasPrefix(l, "nvme") || strings.Contains(l, "ssd") || strings.Contains(l, "m.2")
}

func driveLabel(d model.Drive) string {
	if d.Model != "" {
		return d.Name + " (" + d.Model + ")"
	}
	return d.Name
}

func tempCond(key, kind, subject string, v, limit float64, what string) cond {
	return cond{key: key, kind: kind, subject: subject, value: v, limit: limit,
		detail: fmt.Sprintf("%s %.0f°C (limit %.0f°C)", what, v, limit),
		firing: v >= limit, clear: v < limit-hysteresC}
}

// Evaluate checks one fresh reading from a machine.
func (a *alertMgr) Evaluate(n Node, st *model.Stats) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cfg := a.cfg
	var conds []cond
	id := n.ID

	// The machine is reporting again, so any offline alert can clear.
	conds = append(conds, cond{key: id + "|" + kOffline, kind: kOffline, subject: "", detail: "back online", clear: true})

	isVM := n.ParentID != "" || st.Host.VM
	if cfg.CPUTempC > 0 && st.CPU.TempC != nil && !isVM {
		conds = append(conds, tempCond(id+"|"+kCPUTemp, kCPUTemp, "CPU", *st.CPU.TempC, cfg.CPUTempC, "CPU at"))
	}
	if cfg.GPUTempC > 0 {
		for _, g := range st.GPUs {
			if g.TempC != nil {
				subj := fmt.Sprintf("GPU %d (%s)", g.Index, g.Name)
				conds = append(conds, tempCond(fmt.Sprintf("%s|%s|%d", id, kGPUTemp, g.Index), kGPUTemp, subj, *g.TempC, cfg.GPUTempC, subj+" at"))
			}
		}
	}

	// Drive temperatures: SMART drives (know their type) first, then other sensors.
	covered := map[string]bool{}
	diskTemp := func(name, kind, label string, t float64) {
		limit, k := cfg.HDDTempC, kHDDTemp
		if isSSD(name, kind) {
			limit, k = cfg.SSDTempC, kSSDTemp
		}
		if limit > 0 {
			conds = append(conds, tempCond(id+"|"+k+"|"+name, k, label, t, limit, label+" at"))
		}
	}
	for _, d := range st.Drives {
		covered[d.Name] = true
		if d.TempC != nil && !d.Standby {
			diskTemp(d.Name, d.Kind, driveLabel(d), *d.TempC)
		}
	}
	for _, t := range st.DiskTemps {
		dup := false
		for name := range covered {
			if strings.HasPrefix(name, t.Name) || strings.HasPrefix(t.Name, name) {
				dup = true
			}
		}
		if !dup {
			diskTemp(t.Name, "", t.Name, t.TempC)
		}
	}

	// Drive health.
	for _, d := range st.Drives {
		if d.Standby {
			continue // no fresh data from a sleeping drive
		}
		dk := d.Serial
		if dk == "" {
			dk = d.Name
		}
		label := driveLabel(d)
		if cfg.DriveCheck {
			conds = append(conds, cond{key: id + "|" + kFailed + "|" + dk, kind: kFailed, subject: label, immediate: true,
				detail: label + ": drive self-assessment FAILED — back up its data and replace it",
				firing: d.Health == "FAILED", clear: d.Health == "PASSED"})
			if c, ok := a.counterCond(id, dk, label, kSectors, sectorCount(d), sectorDetail(d)); ok {
				conds = append(conds, c)
			}
			if d.MediaErrors != nil {
				if c, ok := a.counterCond(id, dk, label, kMedia, *d.MediaErrors, fmt.Sprintf("%d media errors", *d.MediaErrors)); ok {
					conds = append(conds, c)
				}
			}
		}
		if cfg.WearPct > 0 && d.PercentUsed != nil {
			conds = append(conds, cond{key: id + "|" + kWear + "|" + dk, kind: kWear, subject: label, immediate: true,
				value: *d.PercentUsed, limit: cfg.WearPct,
				detail: fmt.Sprintf("%s has used %.0f%% of its rated life (limit %.0f%%)", label, *d.PercentUsed, cfg.WearPct),
				firing: *d.PercentUsed >= cfg.WearPct, clear: *d.PercentUsed < cfg.WearPct})
		}
	}

	seen := map[string]bool{}
	a.apply(id, n.Name, conds, seen)
}

func sectorCount(d model.Drive) uint64 {
	var s uint64
	for _, p := range []*uint64{d.Reallocated, d.Pending, d.Uncorrectable} {
		if p != nil {
			s += *p
		}
	}
	return s
}

func sectorDetail(d model.Drive) string {
	var parts []string
	add := func(p *uint64, what string) {
		if p != nil && *p > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", *p, what))
		}
	}
	add(d.Reallocated, "reallocated")
	add(d.Pending, "pending")
	add(d.Uncorrectable, "uncorrectable")
	if len(parts) == 0 {
		return "no bad sectors"
	}
	return strings.Join(parts, ", ") + " sectors"
}

// counterCond handles values that only matter when they appear or grow
// (bad sectors, media errors): alert when > 0, and alert again if it rises.
func (a *alertMgr) counterCond(id, dk, label, kind string, v uint64, what string) (cond, bool) {
	key := id + "|" + kind + "|" + dk
	last, known := a.st.Counter[key]
	c := cond{key: key, kind: kind, subject: label, value: float64(v), immediate: true,
		detail: label + ": " + what, firing: v > 0, clear: v == 0}
	if v > 0 && known && v > last {
		// It grew: drop the active alert so it fires again and a fresh email goes out.
		delete(a.st.Active, key)
		c.detail = fmt.Sprintf("%s: %s (was %d)", label, what, last)
	}
	a.st.Counter[key] = v
	return c, true
}

// CheckOffline raises an alert for machines that stopped reporting.
func (a *alertMgr) CheckOffline(nodes []*nodeState) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cfg.OfflineMin <= 0 {
		return
	}
	limit := time.Duration(a.cfg.OfflineMin) * time.Minute
	for _, n := range nodes {
		n.mu.RLock()
		node, lastSeen, online := n.Node, n.lastSeen, n.online
		n.mu.RUnlock()
		if lastSeen == 0 || online {
			continue
		}
		gone := time.Since(time.UnixMilli(lastSeen))
		if gone < limit {
			continue
		}
		key := node.ID + "|" + kOffline
		if _, active := a.st.Active[key]; active {
			continue
		}
		mins := gone.Round(time.Minute).Minutes()
		a.apply(node.ID, node.Name, []cond{{key: key, kind: kOffline, immediate: true, firing: true, value: mins,
			detail: fmt.Sprintf("not reporting for %.0f minutes", mins)}}, map[string]bool{})
	}
}

// Ack marks active alerts as all good. They leave the dashboard and send no
// "resolved" email, but stay tracked: if one clears and comes back, or a bad
// sector count grows, it alerts again as usual. Returns how many were marked.
func (a *alertMgr) Ack(keys []string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now().UnixMilli()
	n := 0
	for _, k := range keys {
		al, ok := a.st.Active[k]
		if !ok || al.Acked {
			continue
		}
		al.Acked = true
		a.st.Active[k] = al
		h := al
		h.At = now
		a.recordLocked(h)
		n++
	}
	if n > 0 {
		a.saveStateLocked()
	}
	return n
}

// unackedLocked counts the alerts still shown on the dashboard.
func (a *alertMgr) unackedLocked() int {
	n := 0
	for _, al := range a.st.Active {
		if !al.Acked {
			n++
		}
	}
	return n
}

// Forget drops alerts for a removed machine.
func (a *alertMgr) Forget(nodeID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, al := range a.st.Active {
		if al.NodeID == nodeID {
			delete(a.st.Active, k)
		}
	}
	a.saveStateLocked()
}

// ---- email ----

var scenarioTitle = map[string]string{
	kCPUTemp: "CPU temperature", kGPUTemp: "GPU temperature", kSSDTemp: "SSD temperature", kHDDTemp: "HDD temperature",
	kFailed: "Drive failing", kSectors: "Bad sectors", kMedia: "NVMe media errors", kWear: "SSD wear", kOffline: "Machine offline",
}

// buildEmail renders the default template: one section per scenario, and only
// the scenarios that triggered appear.
func buildEmail(events []Alert, active int, dashURL string, now time.Time) (subject, body string) {
	var fired, resolved []Alert
	for _, e := range events {
		if e.Resolved {
			resolved = append(resolved, e)
		} else {
			fired = append(fired, e)
		}
	}
	byKind := map[string][]Alert{}
	for _, e := range fired {
		byKind[e.Kind] = append(byKind[e.Kind], e)
	}
	var kinds []string
	for _, k := range scenarioOrder {
		if len(byKind[k]) > 0 {
			kinds = append(kinds, scenarioTitle[k])
		}
	}

	switch {
	case len(fired) == 1:
		subject = fmt.Sprintf("Sauron alert: %s — %s", scenarioTitle[fired[0].Kind], fired[0].Node)
	case len(fired) > 1:
		subject = fmt.Sprintf("Sauron: %d alerts — %s", len(fired), strings.Join(kinds, ", "))
	default:
		subject = fmt.Sprintf("Sauron: %d resolved", len(resolved))
	}

	var b strings.Builder
	if len(fired) > 0 {
		fmt.Fprintf(&b, "Sauron found %d problem%s at %s.\n", len(fired), plural(len(fired)), now.Format("Jan 2, 3:04 PM"))
	} else {
		fmt.Fprintf(&b, "Update from Sauron at %s.\n", now.Format("Jan 2, 3:04 PM"))
	}
	for _, k := range scenarioOrder {
		list := byKind[k]
		if len(list) == 0 {
			continue
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Node < list[j].Node })
		fmt.Fprintf(&b, "\n%s\n", scenarioTitle[k])
		for _, e := range list {
			fmt.Fprintf(&b, "  • %s: %s\n", e.Node, e.Detail)
		}
	}
	if len(resolved) > 0 {
		b.WriteString("\nResolved\n")
		for _, e := range resolved {
			what := scenarioTitle[e.Kind]
			if e.Subject != "" {
				what += " — " + e.Subject
			}
			fmt.Fprintf(&b, "  • %s: %s back to normal\n", e.Node, what)
		}
	}
	fmt.Fprintf(&b, "\nStill active: %d alert%s.\n", active, plural(active))
	if dashURL != "" {
		fmt.Fprintf(&b, "Dashboard: %s\n", dashURL)
	}
	b.WriteString("\n— Sauron\n")
	return subject, b.String()
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// Run sends queued alerts every 30s as one email, and checks for offline machines.
func (a *alertMgr) Run(nodes func() []*nodeState) {
	for range time.Tick(30 * time.Second) {
		a.CheckOffline(nodes())
		a.flush()
	}
}

func (a *alertMgr) flush() {
	a.mu.Lock()
	if len(a.pending) == 0 {
		a.mu.Unlock()
		return
	}
	cfg := a.cfg
	if !cfg.EmailEnabled || cfg.SMTPHost == "" || cfg.To == "" {
		a.pending = nil // nothing to send to; alerts still show on the dashboard
		a.mu.Unlock()
		return
	}
	events := a.pending
	active := a.unackedLocked()
	a.mu.Unlock()

	subject, body := buildEmail(events, active, a.publicURL, time.Now())
	err := a.send(cfg, subject, body)

	a.mu.Lock()
	defer a.mu.Unlock()
	if err != nil {
		a.lastErr = err.Error()
		log.Printf("alert email failed: %v", err)
		return // keep them pending; retried next tick
	}
	a.pending = a.pending[len(events):]
	a.lastErr, a.lastOK = "", time.Now().UnixMilli()
}

// ---- HTTP ----

type alertsView struct {
	Config      AlertConfig `json:"config"`
	HasPassword bool        `json:"hasPassword"`
	Active      []Alert     `json:"active"`
	History     []Alert     `json:"history"`
	LastError   string      `json:"lastError,omitempty"`
	LastSent    int64       `json:"lastSent,omitempty"`
}

func (a *alertMgr) handleGet(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cfg := a.cfg
	has := cfg.SMTPPass != ""
	cfg.SMTPPass = "" // never sent back to the browser
	active := make([]Alert, 0, len(a.st.Active))
	for _, al := range a.st.Active {
		if !al.Acked {
			active = append(active, al)
		}
	}
	sort.Slice(active, func(i, j int) bool { return active[i].Since > active[j].Since })
	hist := a.st.History
	if len(hist) > 50 {
		hist = hist[:50]
	}
	writeJSON(w, 200, alertsView{Config: cfg, HasPassword: has, Active: active, History: hist, LastError: a.lastErr, LastSent: a.lastOK})
}

func validAlertConfig(c *AlertConfig) error {
	c.SMTPHost = strings.TrimSpace(c.SMTPHost)
	c.From, c.To = strings.TrimSpace(c.From), strings.TrimSpace(c.To)
	if strings.ContainsAny(c.SMTPHost+c.From+c.To+c.SMTPUser, "\r\n") {
		return fmt.Errorf("line breaks are not allowed")
	}
	switch c.SMTPSecurity {
	case "starttls", "tls", "none":
	default:
		return fmt.Errorf("security must be starttls, tls or none")
	}
	if c.SMTPPort < 0 || c.SMTPPort > 65535 {
		return fmt.Errorf("bad SMTP port")
	}
	if c.EmailEnabled {
		if c.SMTPHost == "" || c.SMTPPort == 0 {
			return fmt.Errorf("SMTP server and port are required")
		}
		if _, err := mail.ParseAddress(c.From); err != nil {
			return fmt.Errorf("From address: %v", err)
		}
		if _, err := mail.ParseAddressList(c.To); err != nil {
			return fmt.Errorf("To address: %v", err)
		}
	}
	for _, v := range []float64{c.CPUTempC, c.GPUTempC, c.SSDTempC, c.HDDTempC} {
		if v < 0 || v > 150 {
			return fmt.Errorf("temperature limits must be between 0 (off) and 150")
		}
	}
	if c.WearPct < 0 || c.WearPct > 100 || c.OfflineMin < 0 || c.OfflineMin > 10080 {
		return fmt.Errorf("wear must be 0-100%% and offline 0-10080 minutes")
	}
	return nil
}

func (a *alertMgr) handlePut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AlertConfig
		ClearPassword bool `json:"clearPassword"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		writeJSON(w, 400, map[string]string{"error": "bad request"})
		return
	}
	c := req.AlertConfig
	a.mu.Lock()
	defer a.mu.Unlock()
	// The saved password may only be reused with the same server and username;
	// otherwise anyone with dashboard access could point Sauron at their own
	// SMTP server, press "Send test" and receive the password.
	sameServer := strings.EqualFold(strings.TrimSpace(c.SMTPHost), a.cfg.SMTPHost) && c.SMTPUser == a.cfg.SMTPUser
	if c.SMTPPass == "" && !req.ClearPassword && a.cfg.SMTPPass != "" && !sameServer {
		writeJSON(w, 400, map[string]string{"error": "Re-enter the SMTP password when you change the server or username."})
		return
	}
	if c.SMTPPass == "" && !req.ClearPassword {
		c.SMTPPass = a.cfg.SMTPPass // blank field = keep the saved password
	}
	if err := validAlertConfig(&c); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if err := writeFile0600(a.cfgPath, c); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	a.cfg = c
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *alertMgr) handleAck(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Keys []string `json:"keys"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Keys) == 0 || len(req.Keys) > 1000 {
		writeJSON(w, 400, map[string]string{"error": "bad request"})
		return
	}
	writeJSON(w, 200, map[string]int{"acked": a.Ack(req.Keys)})
}

func (a *alertMgr) handleTest(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()
	if cfg.SMTPHost == "" || cfg.To == "" {
		writeJSON(w, 400, map[string]string{"error": "Save your email settings first."})
		return
	}
	now := time.Now()
	sample := []Alert{
		{Kind: kCPUTemp, Node: "example-server", Detail: "CPU at 91°C (limit 85°C)"},
		{Kind: kSectors, Node: "example-nas", Detail: "sdb (example HDD): 8 reallocated sectors"},
	}
	subject, body := buildEmail(sample, 2, a.publicURL, now)
	subject = "[Test] " + subject
	body = "This is a test email from Sauron. Real alerts look like this:\n\n" + body
	if err := a.send(cfg, subject, body); err != nil {
		writeJSON(w, 502, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}
