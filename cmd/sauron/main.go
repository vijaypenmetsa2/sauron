// Sauron: the all-seeing dashboard that polls Nazgul agents.
package main

import (
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"mordor/internal/model"
)

const version = model.Version

//go:embed web
var webFS embed.FS

//go:embed scripts
var scriptFS embed.FS

type config struct {
	Port         string
	DataDir      string
	BinDir       string
	Token        string
	PublicURL    string
	PollInterval time.Duration // default; the UI can change it (saved in settings.json)
	HistoryMin   int
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func loadConfig() config {
	c := config{
		Port:      env("PORT", "8080"),
		DataDir:   env("DATA_DIR", "/data"),
		BinDir:    env("BIN_DIR", "/app/bin"),
		Token:     os.Getenv("TOKEN"),
		PublicURL: strings.TrimRight(os.Getenv("PUBLIC_URL"), "/"),
	}
	c.PollInterval, _ = time.ParseDuration(env("POLL_INTERVAL", "2s"))
	c.PollInterval = clampPoll(c.PollInterval)
	c.HistoryMin, _ = strconv.Atoi(env("HISTORY_MINUTES", "60"))
	if c.HistoryMin < 5 {
		c.HistoryMin = 5
	}
	os.MkdirAll(c.DataDir, 0o755)

	// Persist a generated token so agents keep working across restarts.
	if c.Token == "" {
		p := filepath.Join(c.DataDir, "token")
		if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) > 0 {
			c.Token = strings.TrimSpace(string(b))
		} else {
			buf := make([]byte, 20)
			rand.Read(buf)
			c.Token = hex.EncodeToString(buf)
			os.WriteFile(p, []byte(c.Token), 0o600)
		}
	}
	return c
}

func main() {
	cfg := loadConfig()
	st := newStore(cfg)
	st.load()
	st.startAll()

	mux := http.NewServeMux()
	plugs := newPlugMgr(cfg.DataDir, st.interval, cfg.HistoryMin)
	st.wall = plugs.wallPower
	alerts := newAlertMgr(cfg.DataDir, cfg.PublicURL)
	st.onStats = alerts.Evaluate
	go alerts.Run(st.list)
	api := &apiHandler{cfg: cfg, st: st, plugs: plugs, alerts: alerts}
	auth := newAuth(cfg.DataDir)

	// Protected (UI + management API)
	prot := http.NewServeMux()
	prot.HandleFunc("GET /api/overview", api.overview)
	prot.HandleFunc("GET /api/config", api.config)
	prot.HandleFunc("GET /api/nodes/{id}", api.nodeDetail)
	prot.HandleFunc("POST /api/nodes", api.addNode)
	prot.HandleFunc("PUT /api/nodes/{id}", api.updateNode)
	prot.HandleFunc("DELETE /api/nodes/{id}", api.deleteNode)
	prot.HandleFunc("POST /api/nodes/order", api.reorder)
	prot.HandleFunc("PUT /api/settings", api.putSettings)
	layout := newLayoutStore(cfg.DataDir)
	prot.HandleFunc("GET /api/layout", layout.handleGet)
	prot.HandleFunc("PUT /api/layout", layout.handlePut)
	prot.HandleFunc("GET /api/alerts", alerts.handleGet)
	prot.HandleFunc("PUT /api/alerts/config", alerts.handlePut)
	prot.HandleFunc("POST /api/alerts/test", alerts.handleTest)
	prot.HandleFunc("POST /api/alerts/ack", alerts.handleAck)
	prot.HandleFunc("GET /api/plugs", plugs.handleList)
	prot.HandleFunc("PUT /api/plugs/account", plugs.handleAccount)
	prot.HandleFunc("POST /api/plugs", plugs.handleAdd)
	prot.HandleFunc("PUT /api/plugs/{id}", plugs.handleUpdate)
	prot.HandleFunc("DELETE /api/plugs/{id}", plugs.handleDelete)
	prot.HandleFunc("PUT /api/account", auth.handleAccount)
	prot.HandleFunc("POST /api/login", auth.handleLogin)
	prot.HandleFunc("POST /api/logout", auth.handleLogout)
	prot.HandleFunc("GET /api/session", auth.handleSession)
	sub, _ := fs.Sub(webFS, "web")
	prot.HandleFunc("GET /login", func(w http.ResponseWriter, r *http.Request) {
		if !auth.enabled() {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		b, _ := fs.ReadFile(sub, "login.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(b)
	})
	prot.Handle("GET /", http.FileServer(http.FS(sub)))
	mux.Handle("/", securityHeaders(auth.protect(prot)))

	// Public (used by install one-liners; registration needs the token)
	mux.HandleFunc("POST /api/register", api.register)
	mux.HandleFunc("GET /download/{file}", api.download)
	for _, s := range []string{"install.sh", "uninstall.sh", "update.sh", "install.ps1", "uninstall.ps1", "update.ps1", "docker-entry.sh"} {
		name := s
		mux.HandleFunc("GET /"+name, func(w http.ResponseWriter, r *http.Request) { api.script(w, r, name) })
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })

	log.Printf("Sauron %s watching on :%s (refresh %s)", version, cfg.Port, st.interval())
	log.Printf("Agent token: %s", cfg.Token)
	handler := logReq(hostGuard(cfg.PublicURL, limitBody(mux)))
	srv := &http.Server{Addr: ":" + cfg.Port, Handler: handler, ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, IdleTimeout: 120 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func logReq(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") || r.Method != http.MethodGet {
			log.Printf("%s %s %s", clientIP(r), r.Method, r.URL.Path)
		}
		h.ServeHTTP(w, r)
	})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func clampPoll(d time.Duration) time.Duration {
	if d < 500*time.Millisecond {
		return 500 * time.Millisecond
	}
	if d > 5*time.Second {
		return 5 * time.Second
	}
	return d
}

var binName = regexp.MustCompile(`^nazgul-(linux|darwin|windows|freebsd)-(amd64|arm64|arm|386)(\.exe)?$`)
