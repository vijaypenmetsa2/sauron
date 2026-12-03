// Sauron: the all-seeing dashboard that polls Nazgul agents.
package main

import (
	"crypto/rand"
	"crypto/subtle"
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
)

const version = "1.0.0"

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
	Password     string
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
		Password:  os.Getenv("PASSWORD"),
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
	api := &apiHandler{cfg: cfg, st: st}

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
	sub, _ := fs.Sub(webFS, "web")
	prot.Handle("GET /", http.FileServer(http.FS(sub)))
	mux.Handle("/", basicAuth(cfg.Password, prot))

	// Public (used by install one-liners; registration needs the token)
	mux.HandleFunc("POST /api/register", api.register)
	mux.HandleFunc("GET /download/{file}", api.download)
	for _, s := range []string{"install.sh", "uninstall.sh", "install.ps1", "uninstall.ps1", "docker-entry.sh"} {
		name := s
		mux.HandleFunc("GET /"+name, func(w http.ResponseWriter, r *http.Request) { api.script(w, r, name) })
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })

	log.Printf("Sauron %s watching on :%s (refresh %s)", version, cfg.Port, st.interval())
	log.Printf("Agent token: %s", cfg.Token)
	srv := &http.Server{Addr: ":" + cfg.Port, Handler: logReq(mux), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func basicAuth(pass string, h http.Handler) http.Handler {
	if pass == "" {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, p, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(p), []byte(pass)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="Sauron"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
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
