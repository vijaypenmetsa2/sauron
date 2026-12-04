package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// fakePlug implements the device side of KLAP v2, written independently of
// the client from python-kasa's description, so the test checks the client
// against the protocol rather than against itself.
type fakePlug struct {
	t              *testing.T
	auth           []byte
	local, remote  []byte
	key, iv, sig   []byte
	handshakeDone  bool
	requests       int
	expireAfterReq int // send 403 once after this many requests (0 = never)
}

func h256(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func (f *fakePlug) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	switch r.URL.Path {
	case "/app/handshake1":
		f.local = body
		f.remote = []byte("0123456789abcdef")
		http.SetCookie(w, &http.Cookie{Name: "TP_SESSIONID", Value: "SESS1"})
		http.SetCookie(w, &http.Cookie{Name: "TIMEOUT", Value: "86400"})
		w.Write(append(append([]byte{}, f.remote...), h256(f.local, f.remote, f.auth)...))
	case "/app/handshake2":
		if c, _ := r.Cookie("TP_SESSIONID"); c == nil || c.Value != "SESS1" {
			w.WriteHeader(403)
			return
		}
		if string(body) != string(h256(f.remote, f.local, f.auth)) {
			w.WriteHeader(403)
			return
		}
		seed := append(append(append([]byte{}, f.local...), f.remote...), f.auth...)
		f.key = h256([]byte("lsk"), seed)[:16]
		full := h256([]byte("iv"), seed)
		f.iv = full[:12]
		f.sig = h256([]byte("ldk"), seed)[:28]
		f.handshakeDone = true
	case "/app/request":
		if !f.handshakeDone {
			w.WriteHeader(403)
			return
		}
		f.requests++
		if f.expireAfterReq > 0 && f.requests == f.expireAfterReq {
			f.handshakeDone = false
			w.WriteHeader(403)
			return
		}
		seq, err := strconv.ParseInt(r.URL.Query().Get("seq"), 10, 32)
		if err != nil {
			f.t.Fatalf("bad seq: %v", err)
		}
		sb := make([]byte, 4)
		binary.BigEndian.PutUint32(sb, uint32(int32(seq)))
		if string(body[:32]) != string(h256(f.sig, sb, body[32:])) {
			f.t.Fatalf("request signature mismatch")
		}
		block, _ := aes.NewCipher(f.key)
		ivs := append(append([]byte{}, f.iv...), sb...)
		pt := append([]byte{}, body[32:]...)
		cipher.NewCBCDecrypter(block, ivs).CryptBlocks(pt, pt)
		pt = pt[:len(pt)-int(pt[len(pt)-1])]
		var req struct {
			Method string `json:"method"`
			UUID   string `json:"terminal_uuid"`
			Time   int64  `json:"request_time_milis"`
		}
		if err := json.Unmarshal(pt, &req); err != nil {
			f.t.Fatalf("request not JSON: %q", pt)
		}
		if req.UUID == "" || req.Time == 0 {
			f.t.Fatalf("missing envelope fields: %s", pt)
		}
		var resp string
		switch req.Method {
		case "get_energy_usage":
			resp = `{"error_code":0,"result":{"today_runtime":100,"month_runtime":2000,"today_energy":812,"month_energy":24500,"current_power":87654}}`
		case "get_device_info":
			resp = `{"error_code":0,"result":{"device_on":true,"model":"P115","nickname":"` + base64.StdEncoding.EncodeToString([]byte("Server plug")) + `"}}`
		default:
			resp = `{"error_code":-1}`
		}
		ct := []byte(resp)
		n := aes.BlockSize - len(ct)%aes.BlockSize
		ct = append(ct, []byte(strings.Repeat(string(rune(n)), n))...)
		cipher.NewCBCEncrypter(block, ivs).CryptBlocks(ct, ct)
		w.Write(append(h256(f.sig, sb, ct), ct...))
	default:
		w.WriteHeader(404)
	}
}

func sha1h(s string) []byte { h := sha1.Sum([]byte(s)); return h[:] }

func newFake(t *testing.T, email, pass string) (*fakePlug, string) {
	f := &fakePlug{t: t, auth: h256(sha1h(email), sha1h(pass))}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, strings.TrimPrefix(srv.URL, "http://")
}

func TestKlapReadsEnergy(t *testing.T) {
	_, host := newFake(t, "owner@example.com", "hunter22")
	cl := newKlapClient(host, klapAuthHash("owner@example.com", "hunter22"))
	r := readPlug(context.Background(), cl)
	if !r.Online || r.Error != "" {
		t.Fatalf("not online: %+v", r)
	}
	if r.PowerW == nil || *r.PowerW != 87.654 {
		t.Fatalf("power = %v, want 87.654 W", r.PowerW)
	}
	if *r.TodayWh != 812 || *r.MonthWh != 24500 {
		t.Fatalf("energy = %v/%v", *r.TodayWh, *r.MonthWh)
	}
	if r.Model != "P115" || r.Nick != "Server plug" || r.On == nil || !*r.On {
		t.Fatalf("info = %+v", r)
	}
	// second read reuses the session (seq keeps counting)
	if r2 := readPlug(context.Background(), cl); !r2.Online {
		t.Fatalf("second read failed: %s", r2.Error)
	}
}

func TestKlapWrongPassword(t *testing.T) {
	_, host := newFake(t, "owner@example.com", "hunter22")
	cl := newKlapClient(host, klapAuthHash("owner@example.com", "wrong"))
	r := readPlug(context.Background(), cl)
	if r.Online || !strings.Contains(r.Error, "rejected") {
		t.Fatalf("want auth error, got %+v", r)
	}
}

func TestKlapLowercaseEmailFallback(t *testing.T) {
	_, host := newFake(t, "owner@example.com", "hunter22")
	cl := newKlapClient(host, klapAuthHash("Owner@Example.com", "hunter22"), klapAuthHash("owner@example.com", "hunter22"))
	if r := readPlug(context.Background(), cl); !r.Online {
		t.Fatalf("fallback hash not used: %s", r.Error)
	}
}

func TestKlapRehandshakeOn403(t *testing.T) {
	f, host := newFake(t, "owner@example.com", "hunter22")
	f.expireAfterReq = 3 // plug drops the session on the 3rd request
	cl := newKlapClient(host, klapAuthHash("owner@example.com", "hunter22"))
	for i := 0; i < 3; i++ {
		if r := readPlug(context.Background(), cl); !r.Online {
			t.Fatalf("read %d failed after session drop: %s", i, r.Error)
		}
	}
}
