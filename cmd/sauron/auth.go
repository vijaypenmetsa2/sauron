package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Dashboard login. The password is stored only as a salted PBKDF2-HMAC-SHA256
// hash in DATA_DIR/auth.json; sessions are random 256-bit tokens kept (hashed)
// in memory and handed to the browser as an HttpOnly, SameSite=Strict cookie.

const (
	pbkdfIter     = 600_000 // OWASP 2023 recommendation for PBKDF2-SHA256
	sessionCookie = "sauron_session"
	sessionTTL    = 30 * 24 * time.Hour
	minPassword   = 8
)

type credentials struct {
	Username string `json:"username"`
	Salt     string `json:"salt"`
	Hash     string `json:"hash"`
	Iter     int    `json:"iter"`
}

type session struct {
	user string
	exp  time.Time
}

type failures struct {
	count int
	until time.Time
}

type authMgr struct {
	path     string
	mu       sync.Mutex
	creds    *credentials
	sessions map[string]session // key: sha256(token)
	fails    map[string]*failures
}

func newAuth(dataDir string) *authMgr {
	a := &authMgr{path: filepath.Join(dataDir, "auth.json"), sessions: map[string]session{}, fails: map[string]*failures{}}
	if b, err := os.ReadFile(a.path); err == nil {
		var c credentials
		if json.Unmarshal(b, &c) == nil && c.Hash != "" {
			a.creds = &c
		}
	}
	// Bootstrap from env on first run (USERNAME / PASSWORD in docker-compose).
	if a.creds == nil && os.Getenv("PASSWORD") != "" {
		user := os.Getenv("USERNAME")
		if user == "" {
			user = "admin"
		}
		if err := a.setCreds(user, os.Getenv("PASSWORD")); err == nil {
			log.Printf("login enabled for %q (from PASSWORD env)", user)
		}
	}
	go func() { // drop expired sessions and old failed-login records
		for range time.Tick(time.Hour) {
			a.mu.Lock()
			for k, s := range a.sessions {
				if time.Now().After(s.exp) {
					delete(a.sessions, k)
				}
			}
			for ip, f := range a.fails {
				if time.Now().After(f.until.Add(24 * time.Hour)) {
					delete(a.fails, ip)
				}
			}
			a.mu.Unlock()
		}
	}()
	return a
}

func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := hmac.New(sha256.New, password)
	hLen := prf.Size()
	var out []byte
	for block := 1; len(out) < keyLen; block++ {
		prf.Reset()
		prf.Write(salt)
		prf.Write([]byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)})
		u := prf.Sum(nil)
		t := append([]byte{}, u...)
		for i := 1; i < iter; i++ {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for j := 0; j < hLen; j++ {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func (a *authMgr) enabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.creds != nil
}

func (a *authMgr) username() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.creds == nil {
		return ""
	}
	return a.creds.Username
}

// setCreds hashes and saves a new username/password (file mode 0600).
func (a *authMgr) setCreds(user, pass string) error {
	salt := randBytes(16)
	c := &credentials{Username: user, Salt: hex.EncodeToString(salt), Iter: pbkdfIter,
		Hash: hex.EncodeToString(pbkdf2SHA256([]byte(pass), salt, pbkdfIter, 32))}
	b, _ := json.MarshalIndent(c, "", "  ")
	tmp := a.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, a.path); err != nil {
		return err
	}
	a.mu.Lock()
	a.creds = c
	a.mu.Unlock()
	return nil
}

func (a *authMgr) clearCreds() error {
	if err := os.Remove(a.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	a.mu.Lock()
	a.creds = nil
	a.sessions = map[string]session{}
	a.mu.Unlock()
	return nil
}

// check verifies a username/password in constant time.
func (a *authMgr) check(user, pass string) bool {
	a.mu.Lock()
	c := a.creds
	a.mu.Unlock()
	if c == nil {
		return false
	}
	salt, _ := hex.DecodeString(c.Salt)
	want, _ := hex.DecodeString(c.Hash)
	got := pbkdf2SHA256([]byte(pass), salt, c.Iter, len(want))
	okPass := subtle.ConstantTimeCompare(got, want) == 1
	okUser := subtle.ConstantTimeCompare([]byte(strings.ToLower(user)), []byte(strings.ToLower(c.Username))) == 1
	return okPass && okUser
}

func tokenKey(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

func (a *authMgr) newSession(w http.ResponseWriter, r *http.Request, user string) {
	tok := base64.RawURLEncoding.EncodeToString(randBytes(32))
	a.mu.Lock()
	a.sessions[tokenKey(tok)] = session{user: user, exp: time.Now().Add(sessionTTL)}
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: tok, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r), MaxAge: int(sessionTTL.Seconds())})
}

func (a *authMgr) sessionUser(r *http.Request) (string, string) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return "", ""
	}
	k := tokenKey(c.Value)
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[k]
	if !ok || time.Now().After(s.exp) {
		delete(a.sessions, k)
		return "", ""
	}
	return s.user, k
}

// dropSessions logs everyone out except the session key given (may be "").
func (a *authMgr) dropSessions(keep string) {
	a.mu.Lock()
	for k := range a.sessions {
		if k != keep {
			delete(a.sessions, k)
		}
	}
	a.mu.Unlock()
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

// sameOrigin rejects cross-site state changes (defence in depth on top of SameSite).
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true // non-browser clients
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

var publicPaths = map[string]bool{"/login": true, "/login.html": true, "/login.js": true, "/style.css": true, "/favicon.svg": true,
	"/api/login": true, "/api/logout": true, "/api/session": true}

func (a *authMgr) protect(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !sameOrigin(r) {
			writeJSON(w, 403, map[string]string{"error": "cross-origin request blocked"})
			return
		}
		if !a.enabled() || publicPaths[r.URL.Path] {
			h.ServeHTTP(w, r)
			return
		}
		if u, _ := a.sessionUser(r); u != "" {
			h.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeJSON(w, 401, map[string]string{"error": "login required"})
			return
		}
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	})
}

// ---- handlers ----

func clientKey(r *http.Request) string { return clientIP(r) }

func (a *authMgr) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct{ Username, Password string }
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
	ip := clientKey(r)

	a.mu.Lock()
	f := a.fails[ip]
	if f != nil && time.Now().Before(f.until) {
		wait := time.Until(f.until).Round(time.Second)
		a.mu.Unlock()
		writeJSON(w, 429, map[string]string{"error": "Too many attempts. Try again in " + wait.String() + "."})
		return
	}
	a.mu.Unlock()

	if !a.enabled() {
		writeJSON(w, 400, map[string]string{"error": "login is not enabled"})
		return
	}
	if !a.check(req.Username, req.Password) {
		a.mu.Lock()
		if f == nil {
			f = &failures{}
			a.fails[ip] = f
		}
		f.count++
		if f.count >= 5 { // lock out, doubling each time: 1m, 2m, 4m … capped at 1h
			d := time.Minute << min(f.count-5, 6)
			f.until = time.Now().Add(d)
		}
		a.mu.Unlock()
		log.Printf("failed login from %s", ip)
		writeJSON(w, 401, map[string]string{"error": "Wrong username or password."})
		return
	}
	a.mu.Lock()
	delete(a.fails, ip)
	a.mu.Unlock()
	a.newSession(w, r, a.username())
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *authMgr) handleLogout(w http.ResponseWriter, r *http.Request) {
	if _, k := a.sessionUser(r); k != "" {
		a.mu.Lock()
		delete(a.sessions, k)
		a.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *authMgr) handleSession(w http.ResponseWriter, r *http.Request) {
	u, _ := a.sessionUser(r)
	writeJSON(w, 200, map[string]any{"authEnabled": a.enabled(), "user": u, "loggedIn": u != "" || !a.enabled()})
}

// handleAccount sets, changes or removes the login. Requires the current
// password whenever a login already exists.
func (a *authMgr) handleAccount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Current  string `json:"currentPassword"`
		Username string `json:"username"`
		Password string `json:"newPassword"`
		Disable  bool   `json:"disable"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req) != nil {
		writeJSON(w, 400, map[string]string{"error": "bad request"})
		return
	}
	if a.enabled() && !a.check(a.username(), req.Current) {
		writeJSON(w, 403, map[string]string{"error": "Current password is wrong."})
		return
	}
	if req.Disable {
		if err := a.clearCreds(); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("login disabled from %s", clientIP(r))
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	user := strings.TrimSpace(req.Username)
	if user == "" || len(user) > 64 {
		writeJSON(w, 400, map[string]string{"error": "Username is required."})
		return
	}
	pass := req.Password
	if pass == "" && a.enabled() {
		pass = req.Current // username-only change
	}
	if len(pass) < minPassword {
		writeJSON(w, 400, map[string]string{"error": "Password must be at least 8 characters."})
		return
	}
	if err := a.setCreds(user, pass); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	// Sign out every other browser; keep (or start) this one.
	_, keep := a.sessionUser(r)
	a.dropSessions(keep)
	if keep == "" {
		a.newSession(w, r, user)
	} else {
		a.mu.Lock()
		s := a.sessions[keep]
		s.user = user
		a.sessions[keep] = s
		a.mu.Unlock()
	}
	log.Printf("login credentials updated from %s", clientIP(r))
	writeJSON(w, 200, map[string]bool{"ok": true})
}
