package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Minimal client for TP-Link's KLAP v2 local protocol, as used by Tapo
// plugs (P110/P115/P110M). Follows python-kasa's KlapTransportV2:
//   auth   = sha256(sha1(email) + sha1(password))
//   hs1    : POST /app/handshake1 {local_seed} -> remote_seed(16) + sha256(local+remote+auth)(32)
//   hs2    : POST /app/handshake2 {sha256(remote+local+auth)}
//   session: AES-128-CBC; key/iv/sig derived from local+remote+auth; each
//            request is sha256(sig+seq+ct) || ct, sent to /app/request?seq=N

func sha1b(b []byte) []byte   { h := sha1.Sum(b); return h[:] }
func sha256b(b []byte) []byte { h := sha256.Sum256(b); return h[:] }
func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// klapAuthHash derives the KLAP v2 credential hash. We store this, never the password.
func klapAuthHash(email, password string) []byte {
	return sha256b(cat(sha1b([]byte(email)), sha1b([]byte(password))))
}

var errAuth = errors.New("Tapo login rejected: check the Tapo account email/password in Settings, and that Third-Party Compatibility is on in the Tapo app")

type klapClient struct {
	host   string
	hashes [][]byte // candidate auth hashes to try (email as typed / lowercased)
	http   *http.Client
	uuid   string

	mu      sync.Mutex
	ready   bool
	expires time.Time
	cookie  string
	key     []byte
	iv      []byte
	sig     []byte
	seq     int32
}

func newKlapClient(host string, hashes ...[]byte) *klapClient {
	u := make([]byte, 16)
	rand.Read(u)
	return &klapClient{host: host, hashes: hashes, uuid: base64.StdEncoding.EncodeToString(sha256b(u)[:16]),
		http: &http.Client{Timeout: 5 * time.Second}}
}

func (c *klapClient) post(ctx context.Context, path string, body []byte) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+c.host+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	if c.cookie != "" {
		req.Header.Set("Cookie", "TP_SESSIONID="+c.cookie)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("plug unreachable: %v", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp, b, err
}

func (c *klapClient) handshake(ctx context.Context) error {
	c.ready, c.cookie = false, ""
	local := make([]byte, 16)
	rand.Read(local)
	resp, body, err := c.post(ctx, "/app/handshake1", local)
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("handshake1: HTTP %d (is this a Tapo plug?)", resp.StatusCode)
	}
	if len(body) != 48 {
		return fmt.Errorf("handshake1: unexpected %d-byte reply (is this a Tapo plug?)", len(body))
	}
	remote, serverHash := body[:16], body[16:]
	for _, ck := range resp.Cookies() {
		if ck.Name == "TP_SESSIONID" {
			c.cookie = ck.Value
		}
	}
	timeout := 24 * time.Hour
	for _, ck := range resp.Cookies() {
		if ck.Name == "TIMEOUT" {
			var s int
			if _, err := fmt.Sscan(ck.Value, &s); err == nil && s > 0 {
				timeout = time.Duration(s) * time.Second
			}
		}
	}

	var auth []byte
	for _, h := range c.hashes {
		if subtle.ConstantTimeCompare(sha256b(cat(local, remote, h)), serverHash) == 1 {
			auth = h
			break
		}
	}
	if auth == nil {
		return errAuth
	}

	resp, _, err = c.post(ctx, "/app/handshake2", sha256b(cat(remote, local, auth)))
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("handshake2: HTTP %d", resp.StatusCode)
	}

	seed := cat(local, remote, auth)
	c.key = sha256b(cat([]byte("lsk"), seed))[:16]
	fulliv := sha256b(cat([]byte("iv"), seed))
	c.iv = fulliv[:12]
	c.seq = int32(binary.BigEndian.Uint32(fulliv[28:32]))
	c.sig = sha256b(cat([]byte("ldk"), seed))[:28]
	c.expires = time.Now().Add(timeout - 20*time.Minute)
	c.ready = true
	return nil
}

func pkcs7Pad(b []byte) []byte {
	n := aes.BlockSize - len(b)%aes.BlockSize
	return append(b, bytes.Repeat([]byte{byte(n)}, n)...)
}

func pkcs7Unpad(b []byte) ([]byte, error) {
	if len(b) == 0 || len(b)%aes.BlockSize != 0 {
		return nil, errors.New("bad padding")
	}
	n := int(b[len(b)-1])
	if n == 0 || n > aes.BlockSize || n > len(b) {
		return nil, errors.New("bad padding")
	}
	return b[:len(b)-n], nil
}

func (c *klapClient) ivFor(seq int32) []byte {
	s := make([]byte, 4)
	binary.BigEndian.PutUint32(s, uint32(seq))
	return cat(c.iv, s)
}

func (c *klapClient) signature(seq int32, ct []byte) []byte {
	s := make([]byte, 4)
	binary.BigEndian.PutUint32(s, uint32(seq))
	return sha256b(cat(c.sig, s, ct))
}

// request sends one encrypted JSON request and returns the decrypted reply.
func (c *klapClient) request(ctx context.Context, payload []byte) ([]byte, error) {
	c.seq++
	seq := c.seq
	block, _ := aes.NewCipher(c.key)
	ct := pkcs7Pad(append([]byte{}, payload...))
	cipher.NewCBCEncrypter(block, c.ivFor(seq)).CryptBlocks(ct, ct)
	body := cat(c.signature(seq, ct), ct)

	resp, rb, err := c.post(ctx, fmt.Sprintf("/app/request?seq=%d", seq), body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == 403 {
		c.ready = false
		return nil, errRetry
	}
	if resp.StatusCode != 200 {
		c.ready = false
		return nil, fmt.Errorf("plug returned HTTP %d", resp.StatusCode)
	}
	if len(rb) < 48 || (len(rb)-32)%aes.BlockSize != 0 {
		c.ready = false
		return nil, errors.New("unexpected reply from plug")
	}
	if subtle.ConstantTimeCompare(rb[:32], c.signature(seq, rb[32:])) != 1 {
		c.ready = false
		return nil, errors.New("reply signature mismatch")
	}
	pt := append([]byte{}, rb[32:]...)
	cipher.NewCBCDecrypter(block, c.ivFor(seq)).CryptBlocks(pt, pt)
	return pkcs7Unpad(pt)
}

var errRetry = errors.New("session expired")

// call runs a SMART method (e.g. "get_energy_usage") and decodes its result.
func (c *klapClient) call(ctx context.Context, method string, result any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	payload, _ := json.Marshal(map[string]any{"method": method, "request_time_milis": time.Now().UnixMilli(), "terminal_uuid": c.uuid})
	var out []byte
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if !c.ready || time.Now().After(c.expires) {
			if err = c.handshake(ctx); err != nil {
				return err
			}
		}
		out, err = c.request(ctx, payload)
		if err == nil || !errors.Is(err, errRetry) {
			break
		}
	}
	if err != nil {
		return err
	}
	var env struct {
		ErrorCode int             `json:"error_code"`
		Result    json.RawMessage `json:"result"`
		Msg       string          `json:"msg"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		return fmt.Errorf("bad JSON from plug: %v", err)
	}
	if env.ErrorCode != 0 {
		c.ready = false // a fresh session fixes most errors
		return fmt.Errorf("plug error %d %s", env.ErrorCode, strings.TrimSpace(env.Msg))
	}
	return json.Unmarshal(env.Result, result)
}
