package main

import "testing"

func TestHostAllowed(t *testing.T) {
	allowed := map[string]bool{"monitor.example.com": true}
	cases := map[string]bool{
		"100.64.0.10:8666":       true, // Tailscale IP
		"192.0.2.10":             true, // LAN IP
		"[fd7a:115c::1]:8666":    true, // IPv6
		"localhost:8090":         true,
		"sauron:8666":            true, // MagicDNS short name
		"sauron.tail1234.ts.net": true, // MagicDNS full name
		"nas.local":              true,
		"monitor.example.com":    true,  // PUBLIC_URL / ALLOWED_HOSTS
		"evil.example:8666":      false, // DNS-rebinding attacker domain
		"attacker.com":           false,
		"":                       false,
	}
	for host, want := range cases {
		if got := hostAllowed(host, allowed); got != want {
			t.Errorf("hostAllowed(%q) = %v, want %v", host, got, want)
		}
	}
}
