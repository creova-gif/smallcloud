package daemon

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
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
	if err := d.alertChannels.set("acme", "https://hooks.example.com/x", "s3"); err != nil {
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
	if err := d.alertChannels.set("acme", "https://hooks.example.com/x", "whsec"); err != nil {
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
	if err := d.SetAlertChannel("org-alpha", secretURL, "whsec"); err != nil {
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
