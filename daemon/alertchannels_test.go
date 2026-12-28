package daemon

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAlertChannelCRUD(t *testing.T) {
	d := newTestServerDaemon(t)
	h := d.HandlerWithAuth("")

	// Missing org_id → 400.
	req := httptest.NewRequest(http.MethodPut, "/v1/alert-channels",
		strings.NewReader(`{"url":"https://hooks.example.com/x"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("put no org: %d", rec.Code)
	}

	// Non-http URL → 400.
	req = httptest.NewRequest(http.MethodPut, "/v1/alert-channels",
		strings.NewReader(`{"org_id":"acme","url":"ftp://x"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("put bad url: %d", rec.Code)
	}

	// Set with secret.
	req = httptest.NewRequest(http.MethodPut, "/v1/alert-channels",
		strings.NewReader(`{"org_id":"acme","url":"https://hooks.example.com/acme","secret":"s3cr3t"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("put channel: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "s3cr3t") {
		t.Fatal("secret leaked in PUT response")
	}

	// GET returns URL but never the secret.
	req = httptest.NewRequest(http.MethodGet, "/v1/alert-channels?org_id=acme", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("get channel: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "s3cr3t") {
		t.Fatal("secret leaked in GET response")
	}
	var ch AlertChannel
	if err := json.Unmarshal(rec.Body.Bytes(), &ch); err != nil || ch.URL == "" {
		t.Fatalf("bad channel JSON: %v %s", err, rec.Body)
	}

	// Unset org → 404.
	req = httptest.NewRequest(http.MethodGet, "/v1/alert-channels?org_id=other", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get missing: %d", rec.Code)
	}

	// Delete.
	req = httptest.NewRequest(http.MethodDelete, "/v1/alert-channels?org_id=acme", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete channel: %d %s", rec.Code, rec.Body)
	}
	req = httptest.NewRequest(http.MethodDelete, "/v1/alert-channels?org_id=acme", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing: %d", rec.Code)
	}
}

func TestAlertChannelSecretPersistsAcrossURLUpdate(t *testing.T) {
	d := newTestServerDaemon(t)
	h := d.HandlerWithAuth("")
	put := func(body string) {
		req := httptest.NewRequest(http.MethodPut, "/v1/alert-channels", strings.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("put: %d %s", rec.Code, rec.Body)
		}
	}
	put(`{"org_id":"acme","url":"https://hooks.example.com/one","secret":"keepme"}`)
	put(`{"org_id":"acme","url":"https://hooks.example.com/two"}`)
	ch, ok := d.alertChannels.get("acme")
	if !ok || ch.Secret != "keepme" || ch.URL != "https://hooks.example.com/two" {
		t.Fatalf("secret not retained on URL update: %+v", ch)
	}
}

func TestAlertChannelNotifiesOnFire(t *testing.T) {
	// The notify test server is loopback — opt out of the SSRF guard.
	t.Setenv("SMALLCLOUD_ALERT_WEBHOOK_ALLOW_PRIVATE", "1")
	var got struct {
		body []byte
		sig  string
	}
	done := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.body, got.sig = b, r.Header.Get("X-SmallCloud-Signature-256")
		w.WriteHeader(http.StatusOK)
		done <- struct{}{}
	}))
	defer srv.Close()

	d := newTestServerDaemon(t)
	h := d.HandlerWithAuth("")
	if err := d.Budget().RegisterApp("acme", "api", 100.0, 80.0); err != nil {
		t.Fatalf("register: %v", err)
	}
	req := httptest.NewRequest(http.MethodPut, "/v1/alert-channels",
		strings.NewReader(`{"org_id":"acme","url":"`+srv.URL+`","secret":"whsec"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("put channel: %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/alerts",
		strings.NewReader(`{"org_id":"acme","app_name":"api","metric":"budget_spend_usd","op":"gte","threshold":50,"severity":"critical","enabled":true}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("put rule: %d %s", rec.Code, rec.Body)
	}

	if _, err := d.RecordSpend("acme", "api", 60.0); err != nil {
		t.Fatalf("spend: %v", err)
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("webhook never arrived")
	}

	var payload WebhookPayload
	if err := json.Unmarshal(got.body, &payload); err != nil {
		t.Fatalf("bad payload: %v", err)
	}
	if payload.Event != "alert_fired" || payload.OrgID != "acme" || payload.AppName != "api" ||
		payload.Metric != "budget_spend_usd" || payload.Value != 60.0 || payload.Severity != "critical" {
		t.Fatalf("payload wrong: %+v", payload)
	}
	mac := hmac.New(sha256.New, []byte("whsec"))
	mac.Write(got.body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if got.sig != want {
		t.Fatalf("bad signature: %q want %q", got.sig, want)
	}
}

func TestAlertChannelPersistsInState(t *testing.T) {
	d := newTestServerDaemon(t)
	if err := d.alertChannels.set("acme", AlertChannel{Kind: "webhook", URL: "https://hooks.example.com/x", Secret: "s3"}); err != nil {
		t.Fatalf("set: %v", err)
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := d.SaveState(path); err != nil {
		t.Fatalf("save: %v", err)
	}
	d2 := newTestServerDaemon(t)
	if err := d2.LoadState(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	ch, ok := d2.alertChannels.get("acme")
	if !ok || ch.URL != "https://hooks.example.com/x" || ch.Secret != "s3" {
		t.Fatalf("channel not restored: %+v", ch)
	}
}

func TestAlertChannelBlocksPrivateTargets(t *testing.T) {
	d := newTestServerDaemon(t)
	h := d.HandlerWithAuth("")
	for _, u := range []string{
		"http://127.0.0.1:8080/hook",
		"http://169.254.169.254/latest/meta-data",
		"http://[::1]/hook",
		"http://localhost:9000/hook",
		"http://10.0.0.5/internal",
	} {
		body := `{"org_id":"acme","url":"` + u + `"}`
		req := httptest.NewRequest(http.MethodPut, "/v1/alert-channels", strings.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("private target %s accepted: %d", u, rec.Code)
		}
	}
	// Opt-out env allows private targets (LAN webhook endpoints).
	t.Setenv("SMALLCLOUD_ALERT_WEBHOOK_ALLOW_PRIVATE", "1")
	req := httptest.NewRequest(http.MethodPut, "/v1/alert-channels",
		strings.NewReader(`{"org_id":"acme","url":"http://127.0.0.1:9/hook"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("opt-out put: %d %s", rec.Code, rec.Body)
	}
}

func TestAlertChannelSecretSealedAtRest(t *testing.T) {
	d := newTestServerDaemon(t)
	d.SetStateKey("test-passphrase")
	if err := d.alertChannels.set("acme", AlertChannel{Kind: "webhook", URL: "https://hooks.example.com/x", Secret: "whsec"}); err != nil {
		t.Fatalf("set: %v", err)
	}
	path := filepath.Join(t.TempDir(), "state.json")
	if err := d.SaveState(path); err != nil {
		t.Fatalf("save: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if strings.Contains(string(raw), "whsec") {
		t.Fatal("alert channel secret stored in plaintext")
	}
	d2 := newTestServerDaemon(t)
	d2.SetStateKey("test-passphrase")
	if err := d2.LoadState(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	ch, ok := d2.alertChannels.get("acme")
	if !ok || ch.Secret != "whsec" {
		t.Fatalf("secret not unsealed on load: %+v", ch)
	}
	// Sealed state without the key must fail loudly, not silently drop.
	d3 := newTestServerDaemon(t)
	if err := d3.LoadState(path); err == nil {
		t.Fatal("expected error loading sealed state without key")
	}
}

func TestSetAlertChannelAuditRedactsURL(t *testing.T) {
	d := newTestServerDaemon(t)
	secretURL := "https://hooks.example.com/services/T00/B00/SECRETPATH123"
	if err := d.SetAlertChannel("org-alpha", AlertChannel{
		Kind: "webhook", URL: secretURL, Secret: "whsec",
	}); err != nil {
		t.Fatalf("set channel: %v", err)
	}
	found := false
	for _, e := range d.audit.Snapshot() {
		if e.Type != "alert_channel_set" {
			continue
		}
		found = true
		if strings.Contains(e.Detail, "SECRETPATH123") {
			t.Fatalf("audit detail leaked webhook path: %q", e.Detail)
		}
		if !strings.Contains(e.Detail, "https://hooks.example.com") {
			t.Fatalf("audit detail missing safe host: %q", e.Detail)
		}
	}
	if !found {
		t.Fatal("expected alert_channel_set audit event")
	}

	if got := auditSafeURL("not a url"); got != "(redacted)" {
		t.Fatalf("auditSafeURL unparseable = %q", got)
	}
	if got := auditSafeURL("https://hooks.slack.com/services/T/B/x"); got != "https://hooks.slack.com" {
		t.Fatalf("auditSafeURL = %q", got)
	}
}

func TestAuditRestoreRedactsLegacyChannelURL(t *testing.T) {
	log := NewAuditLog(10)
	log.Restore([]AuditEvent{{
		ID: 1, Type: "alert_channel_set", OrgID: "org-alpha",
		Detail: "url=https://hooks.example.com/services/T00/B00/LEGACYSECRET",
	}})
	for _, e := range log.Snapshot() {
		if strings.Contains(e.Detail, "LEGACYSECRET") {
			t.Fatalf("restored audit event still leaks webhook path: %q", e.Detail)
		}
		if e.Detail != "url=https://hooks.example.com" {
			t.Fatalf("restored detail = %q", e.Detail)
		}
	}
}

// --- Email alert channel ----------------------------------------------------

// fakeSMTP is a minimal SMTP server capturing the DATA payload. It
// advertises no STARTTLS and no AUTH so smtp.SendMail takes the plaintext
// path — sufficient to verify envelope + message content.
type fakeSMTP struct {
	addr    string
	payload chan string
}

func startFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeSMTP{addr: ln.Addr().String(), payload: make(chan string, 4)}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeSMTP) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	w := bufio.NewWriter(c)
	say := func(s string) { _, _ = w.WriteString(s + "\r\n"); _ = w.Flush() }
	say("220 fake.smtp ESMTP")
	inData := false
	var data strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if inData {
			if line == "." {
				inData = false
				select {
				case f.payload <- data.String():
				default:
				}
				data.Reset()
				say("250 2.0.0 Ok: queued")
				continue
			}
			data.WriteString(line + "\n")
			continue
		}
		cmd := strings.ToUpper(strings.Fields(line)[0])
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			say("250-fake.smtp")
			say("250 8BITMIME")
		case cmd == "MAIL" || cmd == "RCPT":
			say("250 2.1.0 Ok")
		case cmd == "DATA":
			say("354 End data with <CR><LF>.<CR><LF>")
			inData = true
		case cmd == "RSET":
			say("250 2.0.0 Ok")
		case cmd == "NOOP":
			say("250 2.0.0 Ok")
		case cmd == "QUIT":
			say("221 2.0.0 Bye")
			return
		default:
			say("250 2.0.0 Ok")
		}
	}
}

func TestEmailChannelRequiresSMTP(t *testing.T) {
	t.Setenv("SMALLCLOUD_SMTP_ADDR", "")
	t.Setenv("SMALLCLOUD_SMTP_PASSWORD", "")
	t.Setenv("SMALLCLOUD_SMTP_PASSWORD_FILE", "")
	d := newTestServerDaemon(t)
	err := d.SetAlertChannel("org-alpha", AlertChannel{Kind: "email", Email: "ops@example.com"})
	if err == nil || !strings.Contains(err.Error(), "SMTP") {
		t.Fatalf("expected SMTP-required error, got %v", err)
	}
}

func TestEmailChannelValidation(t *testing.T) {
	f := startFakeSMTP(t)
	t.Setenv("SMALLCLOUD_SMTP_ADDR", f.addr)
	t.Setenv("SMALLCLOUD_SMTP_FROM", "alerts@example.com")
	t.Setenv("SMALLCLOUD_SMTP_USER", "")
	t.Setenv("SMALLCLOUD_SMTP_PASSWORD", "")
	t.Setenv("SMALLCLOUD_SMTP_PASSWORD_FILE", "")

	d := newTestServerDaemon(t)
	if err := d.SetAlertChannel("org-alpha", AlertChannel{Kind: "email", Email: "not-an-email"}); err == nil {
		t.Fatal("expected invalid email rejection")
	}
	if err := d.SetAlertChannel("org-alpha", AlertChannel{Kind: "carrier-pigeon", Email: "ops@example.com"}); err == nil {
		t.Fatal("expected invalid kind rejection")
	}
	if err := d.SetAlertChannel("org-alpha", AlertChannel{Kind: "email", Email: "Ops <ops@example.com>"}); err != nil {
		t.Fatalf("display-name email rejected: %v", err)
	}
	ch, ok := d.PublicAlertChannel("org-alpha")
	if !ok || ch.Kind != "email" || ch.Email != "ops@example.com" || ch.Secret != "" {
		t.Fatalf("public channel = %+v ok=%v", ch, ok)
	}
	// Audit must not contain a fake secret path; detail should name kind+email.
	for _, e := range d.audit.Snapshot() {
		if e.Type == "alert_channel_set" && !strings.Contains(e.Detail, "email=ops@example.com") {
			t.Fatalf("audit detail missing email target: %q", e.Detail)
		}
	}
}

func TestNotifyAlertTransitionEmailDelivers(t *testing.T) {
	f := startFakeSMTP(t)
	t.Setenv("SMALLCLOUD_SMTP_ADDR", f.addr)
	t.Setenv("SMALLCLOUD_SMTP_FROM", "alerts@example.com")
	t.Setenv("SMALLCLOUD_SMTP_USER", "")
	t.Setenv("SMALLCLOUD_SMTP_PASSWORD", "")
	t.Setenv("SMALLCLOUD_SMTP_PASSWORD_FILE", "")

	d := newTestServerDaemon(t)
	if err := d.SetAlertChannel("org-alpha", AlertChannel{Kind: "email", Email: "ops@example.com"}); err != nil {
		t.Fatalf("set channel: %v", err)
	}
	rule := AlertRule{ID: "r1", OrgID: "org-alpha", AppName: "web", Metric: "budget_spend_usd",
		Op: "gte", Threshold: 50, Severity: "critical"}
	d.notifyAlertTransition(rule, "web", 87.5, false)

	select {
	case msg := <-f.payload:
		for _, want := range []string{
			"To: ops@example.com",
			"Subject: [smallcloud] alert_fired: org-alpha/web rule r1",
			"event:     alert_fired",
			"value:     87.5000",
		} {
			if !strings.Contains(msg, want) {
				t.Fatalf("email missing %q:\n%s", want, msg)
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no email delivered to fake SMTP within 5s")
	}
}

func TestSendAlertEmailStripsHeaderInjection(t *testing.T) {
	cfg := &smtpConfig{addr: "127.0.0.1:1", from: "a@example.com"}
	// Connection will fail, but the message must already be sanitized —
	// verify indirectly via the clean() path by inspecting a crafted call
	// through a reachable fake server instead.
	f := startFakeSMTP(t)
	cfg.addr = f.addr
	err := sendAlertEmail(cfg, "ops@example.com", "subject\r\nBcc: evil@example.com", "body")
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	select {
	case msg := <-f.payload:
		// CR/LF must be flattened: no injected header may occupy its own line.
		for _, line := range strings.Split(msg, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "Bcc:") {
				t.Fatalf("header injection survived:\n%s", msg)
			}
		}
		if !strings.Contains(msg, "Subject: subject") {
			t.Fatalf("subject mangled:\n%s", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no email delivered")
	}
}
