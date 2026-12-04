package main

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// hostGuard blocks DNS-rebinding attacks: a malicious website can point its
// own domain at Sauron's IP, making the browser treat Sauron as same-origin.
// We only answer to host names you would actually use for Sauron: IP
// addresses, localhost, single-label/MagicDNS names, local-network suffixes,
// the PUBLIC_URL host, and anything listed in ALLOWED_HOSTS (comma-separated).
func hostGuard(publicURL string, h http.Handler) http.Handler {
	allowed := map[string]bool{}
	if u, err := url.Parse(publicURL); err == nil && u.Hostname() != "" {
		allowed[strings.ToLower(u.Hostname())] = true
	}
	for _, a := range strings.Split(os.Getenv("ALLOWED_HOSTS"), ",") {
		if a = strings.ToLower(strings.TrimSpace(a)); a != "" {
			allowed[a] = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostAllowed(r.Host, allowed) {
			http.Error(w, "Unknown host name. If you reach Sauron through this name on purpose, add it to ALLOWED_HOSTS.", http.StatusMisdirectedRequest)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func hostAllowed(hostport string, allowed map[string]bool) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	switch {
	case host == "":
		return false
	case net.ParseIP(host) != nil: // IPs can't be rebound to
		return true
	case allowed[host]:
		return true
	case host == "localhost", strings.HasSuffix(host, ".localhost"):
		return true
	case !strings.Contains(host, "."): // single-label names (Tailscale MagicDNS short names, LAN hostnames)
		return true
	}
	for _, suf := range []string{".ts.net", ".local", ".lan", ".home.arpa", ".internal", ".home", ".localdomain"} {
		if strings.HasSuffix(host, suf) {
			return true
		}
	}
	return false
}

// securityHeaders adds browser hardening, including a strict CSP: the dashboard
// loads only its own scripts (no inline JS), so injected markup can't run code.
func securityHeaders(h http.Handler) http.Handler {
	const csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; " +
		"connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		h.ServeHTTP(w, r)
	})
}

// limitBody caps API request bodies (all of Sauron's are small JSON).
func limitBody(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		}
		h.ServeHTTP(w, r)
	})
}
