package main

import (
	"bufio"
	"encoding/json"
	"io"
	"mime/quotedprintable"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mordor/internal/model"
)

func fptrT(v float64) *float64 { return &v }
func uptrT(v uint64) *uint64   { return &v }

func newTestAlerts(t *testing.T) *alertMgr {
	a := newAlertMgr(t.TempDir(), "http://sauron.example")
	return a
}

func kinds(evs []Alert) []string {
	var k []string
	for _, e := range evs {
		s := e.Kind
		if e.Resolved {
			s = "resolved:" + s
		}
		k = append(k, s)
	}
	return k
}

func TestCPUTempNeedsTwoReadingsAndHysteresis(t *testing.T) {
	a := newTestAlerts(t)
	n := Node{ID: "n1", Name: "server"}
	read := func(c float64) { a.Evaluate(n, &model.Stats{CPU: model.CPU{TempC: fptrT(c)}}) }

	read(90)
	if len(a.pending) != 0 {
		t.Fatalf("one hot reading should not alert yet: %v", kinds(a.pending))
	}
	read(91)
	if got := kinds(a.pending); len(got) != 1 || got[0] != kCPUTemp {
		t.Fatalf("second hot reading should alert: %v", got)
	}
	read(84) // below the limit but within the 3°C margin: still active
	read(83)
	if len(a.pending) != 1 {
		t.Fatalf("should not clear inside the margin: %v", kinds(a.pending))
	}
	read(80)
	if got := kinds(a.pending); len(got) != 2 || got[1] != "resolved:"+kCPUTemp {
		t.Fatalf("should resolve below limit-3: %v", got)
	}
}

func TestVMsSkipCPUTemp(t *testing.T) {
	a := newTestAlerts(t)
	vm := Node{ID: "v", Name: "vm", ParentID: "host"}
	for i := 0; i < 3; i++ {
		a.Evaluate(vm, &model.Stats{CPU: model.CPU{TempC: fptrT(99)}})
	}
	guest := Node{ID: "g", Name: "guest"}
	for i := 0; i < 3; i++ {
		a.Evaluate(guest, &model.Stats{Host: model.Host{VM: true}, CPU: model.CPU{TempC: fptrT(99)}})
	}
	if len(a.pending) != 0 {
		t.Fatalf("VM CPU temps must not alert: %v", kinds(a.pending))
	}
}

func TestDriveTempLimitsBySSDOrHDD(t *testing.T) {
	a := newTestAlerts(t)
	n := Node{ID: "nas", Name: "nas"}
	st := &model.Stats{
		Drives: []model.Drive{
			{Name: "sda", Kind: "HDD", Serial: "H1", TempC: fptrT(42), Health: "PASSED"},
			{Name: "sdb", Kind: "SSD", Serial: "S1", TempC: fptrT(45), Health: "PASSED"},
		},
		DiskTemps: []model.DiskTemp{{Name: "nvme0", TempC: 51}},
	}
	a.Evaluate(n, st)
	a.Evaluate(n, st)
	got := strings.Join(kinds(a.pending), ",")
	if got != kHDDTemp+","+kSSDTemp {
		t.Fatalf("want HDD (42≥40) and NVMe (51≥50) alerts, not the 45°C SSD; got %s", got)
	}
}

func TestBadSectorsAlertOnAppearAndGrowth(t *testing.T) {
	a := newTestAlerts(t)
	n := Node{ID: "nas", Name: "nas"}
	drive := func(realloc uint64) *model.Stats {
		return &model.Stats{Drives: []model.Drive{{Name: "sdb", Kind: "HDD", Serial: "X9", Model: "WDC", Health: "PASSED", Reallocated: uptrT(realloc), Pending: uptrT(0)}}}
	}
	a.Evaluate(n, drive(0))
	if len(a.pending) != 0 {
		t.Fatalf("clean drive alerted: %v", kinds(a.pending))
	}
	a.Evaluate(n, drive(8))
	a.Evaluate(n, drive(8))
	if len(a.pending) != 1 || !strings.Contains(a.pending[0].Detail, "8 reallocated") {
		t.Fatalf("want one alert for 8 sectors: %+v", a.pending)
	}
	a.Evaluate(n, drive(12))
	if len(a.pending) != 2 || !strings.Contains(a.pending[1].Detail, "(was 8)") {
		t.Fatalf("growth should re-alert with the old count: %+v", a.pending)
	}
}

func TestFailedDriveAlertsImmediately(t *testing.T) {
	a := newTestAlerts(t)
	a.Evaluate(Node{ID: "n", Name: "nas"}, &model.Stats{Drives: []model.Drive{{Name: "sdc", Serial: "F1", Health: "FAILED"}}})
	if got := kinds(a.pending); len(got) != 1 || got[0] != kFailed {
		t.Fatalf("failed drive should alert at once: %v", got)
	}
}

func TestEmailTemplateOnlyTriggeredSections(t *testing.T) {
	ev := []Alert{
		{Kind: kSectors, Node: "nas", Detail: "sdb (WDC): 8 reallocated sectors"},
		{Kind: kCPUTemp, Node: "pve", Detail: "CPU at 91°C (limit 85°C)"},
		{Kind: kHDDTemp, Node: "nas", Subject: "sda", Resolved: true},
	}
	subj, body := buildEmail(ev, 2, "http://sauron.example", time.Date(2026, 12, 4, 15, 14, 0, 0, time.UTC))
	if subj != "Sauron: 2 alerts — CPU temperature, Bad sectors" {
		t.Fatalf("subject: %q", subj)
	}
	for _, want := range []string{"CPU temperature\n  • pve: CPU at 91°C", "Bad sectors\n  • nas: sdb", "Resolved\n  • nas: HDD temperature — sda back to normal", "Dashboard: http://sauron.example"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q:\n%s", want, body)
		}
	}
	for _, absent := range []string{"GPU temperature", "SSD temperature", "Machine offline", "Drive failing"} {
		if strings.Contains(body, absent) {
			t.Errorf("body has untriggered section %q", absent)
		}
	}
}

// fakeSMTP accepts one message and returns what it received.
func fakeSMTP(t *testing.T) (addr string, got chan string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	got = make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		say := func(s string) { c.Write([]byte(s + "\r\n")) }
		say("220 fake")
		var msg strings.Builder
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case strings.HasPrefix(cmd, "EHLO"):
				say("250-fake\r\n250 AUTH PLAIN")
			case strings.HasPrefix(cmd, "AUTH"):
				say("235 ok")
			case strings.HasPrefix(cmd, "MAIL"), strings.HasPrefix(cmd, "RCPT"):
				say("250 ok")
			case cmd == "DATA":
				say("354 go")
				for {
					l, _ := r.ReadString('\n')
					if l == ".\r\n" {
						break
					}
					msg.WriteString(l)
				}
				say("250 queued")
			case cmd == "QUIT":
				say("221 bye")
				got <- msg.String()
				return
			}
		}
	}()
	return ln.Addr().String(), got
}

func TestSendMailAndHeaderInjection(t *testing.T) {
	addr, got := fakeSMTP(t)
	host, port, _ := net.SplitHostPort(addr)
	p := 0
	for _, ch := range port {
		p = p*10 + int(ch-'0')
	}
	cfg := AlertConfig{SMTPHost: host, SMTPPort: p, SMTPSecurity: "none", SMTPUser: "u", SMTPPass: "p",
		From: "Sauron <sauron@example.com>", To: "me@example.com"}
	// A machine name with a line break must not be able to add headers.
	if err := sendMail(cfg, "Sauron alert: CPU — evil\r\nBcc: attacker@example.com", "Body line °C\n"); err != nil {
		t.Fatal(err)
	}
	msg := <-got
	hdr, body, _ := strings.Cut(msg, "\r\n\r\n")
	if strings.Contains(hdr, "\r\nBcc:") {
		t.Fatalf("header injection got through:\n%s", hdr)
	}
	if !strings.Contains(hdr, "Subject: =?utf-8?q?") || !strings.Contains(hdr, "To: <me@example.com>") {
		t.Fatalf("unexpected headers:\n%s", hdr)
	}
	dec, _ := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
	if !strings.Contains(string(dec), "Body line °C") {
		t.Fatalf("body not decoded correctly: %q", dec)
	}
}

func TestSavedSMTPPasswordNotReusedForNewServer(t *testing.T) {
	a := newTestAlerts(t)
	a.cfg = AlertConfig{SMTPHost: "smtp.example.com", SMTPPort: 587, SMTPSecurity: "starttls", SMTPUser: "me@example.com", SMTPPass: "secret",
		From: "me@example.com", To: "me@example.com", EmailEnabled: true}
	put := func(body string) int {
		rec := httptest.NewRecorder()
		a.handlePut(rec, httptest.NewRequest("PUT", "/api/alerts/config", strings.NewReader(body)))
		return rec.Code
	}
	base := `"smtpPort":587,"smtpSecurity":"starttls","from":"me@example.com","to":"me@example.com","emailEnabled":true`
	if c := put(`{"smtpHost":"evil.example","smtpUser":"me@example.com",` + base + `}`); c != 400 {
		t.Fatalf("new host with saved password: got %d, want 400", c)
	}
	if c := put(`{"smtpHost":"smtp.example.com","smtpUser":"other",` + base + `}`); c != 400 {
		t.Fatalf("new username with saved password: got %d, want 400", c)
	}
	if a.cfg.SMTPHost != "smtp.example.com" || a.cfg.SMTPPass != "secret" {
		t.Fatalf("config changed after rejected update: %+v", a.cfg)
	}
	if c := put(`{"smtpHost":"smtp.example.com","smtpUser":"me@example.com","cpuTempC":80,` + base + `}`); c != 200 || a.cfg.SMTPPass != "secret" {
		t.Fatalf("same server should keep password: code %d", c)
	}
	if c := put(`{"smtpHost":"smtp2.example.com","smtpUser":"me@example.com","smtpPass":"new",` + base + `}`); c != 200 || a.cfg.SMTPPass != "new" {
		t.Fatalf("new server with new password: code %d", c)
	}
}

func TestAckHidesAlertUntilItGetsWorse(t *testing.T) {
	a := newTestAlerts(t)
	n := Node{ID: "pve", Name: "node2"}
	drive := func(pending uint64) *model.Stats {
		return &model.Stats{Drives: []model.Drive{{Name: "sdc", Kind: "HDD", Serial: "W1", Health: "PASSED", Pending: uptrT(pending)}}}
	}
	visible := func() []Alert {
		rec := httptest.NewRecorder()
		a.handleGet(rec, httptest.NewRequest("GET", "/api/alerts", nil))
		var v alertsView
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		return v.Active
	}

	a.Evaluate(n, drive(2))
	got := visible()
	if len(got) != 1 {
		t.Fatalf("want 1 visible alert, got %+v", got)
	}
	if a.Ack([]string{got[0].Key, "no-such-key"}) != 1 {
		t.Fatal("ack should mark exactly one alert")
	}
	a.pending = nil

	// Same count again: stays hidden, no new email.
	a.Evaluate(n, drive(2))
	if len(visible()) != 0 || len(a.pending) != 0 {
		t.Fatalf("acked alert came back: visible=%v pending=%v", visible(), kinds(a.pending))
	}
	// Survives a restart.
	b := newAlertMgr(filepath.Dir(a.statePath), "")
	if al := b.st.Active[got[0].Key]; !al.Acked {
		t.Fatal("ack not saved to disk")
	}
	// It grows: alerts again.
	a.Evaluate(n, drive(3))
	if len(visible()) != 1 || len(a.pending) != 1 {
		t.Fatalf("growth after ack should alert again: visible=%v pending=%v", visible(), kinds(a.pending))
	}
}

func TestAckedAlertResolvesQuietly(t *testing.T) {
	a := newTestAlerts(t)
	n := Node{ID: "n1", Name: "server"}
	read := func(c float64) { a.Evaluate(n, &model.Stats{CPU: model.CPU{TempC: fptrT(c)}}) }
	read(90)
	read(90)
	a.Ack([]string{"n1|" + kCPUTemp})
	a.pending = nil
	read(70)
	if len(a.pending) != 0 || len(a.st.Active) != 0 {
		t.Fatalf("acked alert should clear without an email: pending=%v active=%d", kinds(a.pending), len(a.st.Active))
	}
	read(90)
	read(90)
	if len(a.pending) != 1 {
		t.Fatalf("a new spike after clearing should alert again: %v", kinds(a.pending))
	}
}
