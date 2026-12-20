package cp

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func post(t *testing.T, h http.Handler, path string, body any) *httptest.ResponseRecorder {
	return postAuth(t, h, path, body, "")
}

func postAuth(t *testing.T, h http.Handler, path string, body any, token string) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAccountOrgLinkRegister(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	s := NewServer(store)
	h := s.Handler()

	rec := post(t, h, "/v1/accounts", map[string]string{"email": "dev@x.io"})
	if rec.Code != http.StatusOK {
		t.Fatalf("account: %d %s", rec.Code, rec.Body)
	}
	var acctOut struct {
		Account Account `json:"account"`
		Token   string  `json:"token"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&acctOut)
	acct := acctOut.Account
	if acctOut.Token == "" {
		t.Fatal("no account token returned")
	}

	// Org + link creation require the account credential — an open
	// endpoint let anyone mint a pairing code on a known account and
	// register a daemon into the victim's org (receives relayed deploys).
	rec = post(t, h, "/v1/orgs", map[string]string{"name": "nope"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthed org create: %d", rec.Code)
	}
	rec = postAuth(t, h, "/v1/orgs", map[string]string{"name": "acme", "compute": "linked"}, acctOut.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("org: %d %s", rec.Code, rec.Body)
	}
	var org Org
	_ = json.NewDecoder(rec.Body).Decode(&org)
	if org.AccountID != acct.ID {
		t.Fatalf("org owner: %s", org.AccountID)
	}

	rec = post(t, h, "/v1/links", map[string]string{"org_id": org.ID})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthed link create: %d", rec.Code)
	}
	// A different account can't mint a pairing code on this org.
	_, otherTok := store.CreateAccount("mallory@x.io")
	rec = postAuth(t, h, "/v1/links", map[string]string{"org_id": org.ID}, otherTok)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign link create: %d", rec.Code)
	}
	rec = postAuth(t, h, "/v1/links", map[string]string{"org_id": org.ID}, acctOut.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("link: %d %s", rec.Code, rec.Body)
	}
	var link Link
	_ = json.NewDecoder(rec.Body).Decode(&link)

	rec = post(t, h, "/v1/daemons/register", map[string]string{"code": link.Code, "label": "home-box"})
	if rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	var reg Registration
	_ = json.NewDecoder(rec.Body).Decode(&reg)
	if reg.Daemon.ID == "" || reg.Secret == "" || reg.Daemon.OrgID != org.ID {
		t.Fatalf("bad register: %+v", reg)
	}
	if reg.Relay.Secret == "" || reg.Relay.Record.OrgScope != "acme" {
		t.Fatalf("no relay token minted: %+v", reg.Relay)
	}

	// One-time use — second register with same code fails.
	rec = post(t, h, "/v1/daemons/register", map[string]string{"code": link.Code})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code reuse: expected 401, got %d", rec.Code)
	}
}

func TestTunnelPollRespond(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	s := NewServer(store)
	h := s.Handler()

	acct, _ := store.CreateAccount("dev@x.io")
	org, _ := store.CreateOrg(acct.ID, "acme", "linked")
	link, _ := store.CreateLink(org.ID)
	reg, _ := store.RegisterDaemon(link.Code, "home")
	d, secret := reg.Daemon, reg.Secret
	auth := "Bearer " + d.ID + ":" + secret

	// Poll with no work → 204 quickly.
	req := httptest.NewRequest(http.MethodGet, "/v1/tunnel/poll?wait_ms=50", nil)
	req.Header.Set("Authorization", auth)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("empty poll: %d", rec.Code)
	}

	// Bad credential → 401.
	req = httptest.NewRequest(http.MethodGet, "/v1/tunnel/poll", nil)
	req.Header.Set("Authorization", "Bearer "+d.ID+":wrong")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad auth: %d", rec.Code)
	}

	// Enqueue a task; poll picks it up; respond resolves the waiter.
	task := TunnelTask{ID: "task_1", Method: "GET", Path: "/v1/apps"}
	ch, err := store.Enqueue(d.ID, task)
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/tunnel/poll?wait_ms=500", nil)
	req.Header.Set("Authorization", auth)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("poll: %d", rec.Code)
	}
	var got TunnelTask
	_ = json.NewDecoder(rec.Body).Decode(&got)
	if got.ID != "task_1" {
		t.Fatalf("wrong task: %+v", got)
	}

	res := TunnelResult{ID: got.ID, Status: 200, Body: []byte(`{"apps":[]}`)}
	b, _ := json.Marshal(res)
	req = httptest.NewRequest(http.MethodPost, "/v1/tunnel/respond", bytes.NewReader(b))
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("respond: %d", rec.Code)
	}
	select {
	case out := <-ch:
		if out.Status != 200 {
			t.Fatalf("relay got %d", out.Status)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter never resolved")
	}
}

func TestRelayEndToEnd(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	s := NewServer(store)
	h := s.Handler()

	acct, acctToken := store.CreateAccount("dev@x.io")
	org, _ := store.CreateOrg(acct.ID, "acme", "linked")
	link, _ := store.CreateLink(org.ID)
	reg, _ := store.RegisterDaemon(link.Code, "home")
	d := reg.Daemon

	// Simulate the daemon side: poll → answer with a canned response.
	go func() {
		for i := 0; i < 40; i++ {
			if task := store.Poll(d.ID, 50*time.Millisecond); task != nil {
				_ = store.Resolve(d.ID, TunnelResult{
					ID: task.ID, Status: 200,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body:    []byte(`{"pong":true}`),
				})
				return
			}
		}
	}()

	req := httptest.NewRequest(http.MethodGet, "/v1/relay/"+d.ID+"/v1/status?org_id=acme&app_name=x", nil)
	req.Header.Set("Authorization", "Bearer "+acctToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("relay: %d %s", rec.Code, rec.Body)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("pong")) {
		t.Fatalf("relay body: %s", rec.Body)
	}
}

func TestRelayUnknownDaemon(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	s := NewServer(store)
	h := s.Handler()
	// No auth → 401 (relay was an unauthenticated org-scoped hole).
	req := httptest.NewRequest(http.MethodGet, "/v1/relay/daemon_nope/v1/apps", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	// Authed but unknown daemon → 404.
	_, tok := store.CreateAccount("dev@x.io")
	req = httptest.NewRequest(http.MethodGet, "/v1/relay/daemon_nope/v1/apps", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func linkedFixture(t *testing.T) (*Store, http.Handler, Account, string, Org, Registration) {
	t.Helper()
	store := NewStore(t.TempDir() + "/state.json")
	h := NewServer(store).Handler()
	acct, token := store.CreateAccount("dev@x.io")
	org, _ := store.CreateOrg(acct.ID, "acme", "linked")
	link, _ := store.CreateLink(org.ID)
	reg, _ := store.RegisterDaemon(link.Code, "home")
	return store, h, acct, token, org, reg
}

func TestDeployRelayAccountScoped(t *testing.T) {
	store, h, acct, token, org, reg := linkedFixture(t)

	// No online daemon yet → 503.
	body := `{"config":{"app":{"org_id":"acme","name":"demo"}},"release_id":"v1"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/deploy", bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 offline, got %d: %s", rec.Code, rec.Body)
	}

	// Wrong account → 403.
	other, otherTok := store.CreateAccount("other@x.io")
	_ = other
	req = httptest.NewRequest(http.MethodPost, "/v1/deploy", bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+otherTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}

	// Hosted org → 501.
	hosted, _ := store.CreateOrg(acct.ID, "hosted-org", "hosted")
	_ = hosted
	hbody := `{"config":{"app":{"org_id":"hosted-org","name":"demo"}},"release_id":"v1"}`
	req = httptest.NewRequest(http.MethodPost, "/v1/deploy", bytes.NewReader([]byte(hbody)))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501, got %d", rec.Code)
	}

	// Daemon online: mark seen + answer the relayed task.
	store.NoteSeen(reg.Daemon.ID)
	go func() {
		for i := 0; i < 200; i++ {
			if task := store.Poll(reg.Daemon.ID, 50*time.Millisecond); task != nil {
				if task.Headers["Authorization"] != "Bearer "+reg.Relay.Secret {
					t.Errorf("task missing relay auth: %v", task.Headers)
				}
				if task.Path != "/v1/deploy" || task.Method != "POST" {
					t.Errorf("bad task: %s %s", task.Method, task.Path)
				}
				_ = store.Resolve(reg.Daemon.ID, TunnelResult{
					ID: task.ID, Status: 200,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body:    []byte(`{"url":"https://demo.acme.example.com"}`),
				})
				return
			}
		}
		t.Error("deploy task never reached tunnel queue")
	}()

	req = httptest.NewRequest(http.MethodPost, "/v1/deploy", bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy: %d %s", rec.Code, rec.Body)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("demo.acme.example.com")) {
		t.Fatalf("deploy body: %s", rec.Body)
	}
	_ = org
}

func TestEventsRelay(t *testing.T) {
	store, h, _, token, org, reg := linkedFixture(t)

	// Unauthed → 401.
	req := httptest.NewRequest(http.MethodGet, "/v1/events?org_id=acme", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// Missing org_id → 400.
	req = httptest.NewRequest(http.MethodGet, "/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec.Code)
	}

	// Wrong account → 403.
	_, otherTok := store.CreateAccount("other@x.io")
	req = httptest.NewRequest(http.MethodGet, "/v1/events?org_id=acme", nil)
	req.Header.Set("Authorization", "Bearer "+otherTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}

	// Daemon online: the id-form org ref must canonicalize to the tenant
	// slug, and app/limit filters must pass through to the daemon query.
	store.NoteSeen(reg.Daemon.ID)
	go func() {
		for i := 0; i < 200; i++ {
			if task := store.Poll(reg.Daemon.ID, 50*time.Millisecond); task != nil {
				if task.Method != "GET" || !strings.HasPrefix(task.Path, "/v1/events?") {
					t.Errorf("bad task: %s %s", task.Method, task.Path)
				}
				if !strings.Contains(task.Path, "org_id=acme") ||
					!strings.Contains(task.Path, "app=demo") ||
					!strings.Contains(task.Path, "limit=5") {
					t.Errorf("query not canonicalized/forwarded: %s", task.Path)
				}
				_ = store.Resolve(reg.Daemon.ID, TunnelResult{
					ID: task.ID, Status: 200,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body:    []byte(`{"events":[{"type":"deploy_succeeded"}]}`),
				})
				return
			}
		}
		t.Error("events task never reached tunnel queue")
	}()

	req = httptest.NewRequest(http.MethodGet,
		"/v1/events?org_id="+org.ID+"&app=demo&limit=5", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("events: %d %s", rec.Code, rec.Body)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("deploy_succeeded")) {
		t.Fatalf("events body: %s", rec.Body)
	}
}

// The app-scoped relays give the console per-app operations: status, logs,
// rollback, canary, visibility, share tokens and delete — all account-auth'd,
// org-canonicalized, verbatim to the org's daemon.
func TestAppRelays(t *testing.T) {
	store, h, _, token, org, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	daemonID := reg.Daemon.ID
	req := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		r := httptest.NewRequest(method, path, rdr)
		r.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// Unauthed → 401 on every relay.
	r := httptest.NewRequest("GET", "/v1/apps/acme/demo/status", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthed status: %d", rec.Code)
	}

	// Status: canonical org + app query, verbatim daemon body.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "GET" ||
			!strings.HasPrefix(task.Path, "/v1/status?") ||
			!strings.Contains(task.Path, "org_id=acme") ||
			!strings.Contains(task.Path, "app_name=demo") {
			t.Errorf("bad status task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    []byte(`{"app_name":"demo","route":{"domain":"demo.acme.example.com"}}`)})
	}()
	rec = req("GET", "/v1/apps/acme/demo/status", nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("demo.acme")) {
		t.Fatalf("status: %d %s", rec.Code, rec.Body)
	}

	// Logs: tail/release_id filters pass through.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if !strings.Contains(task.Path, "app=demo") ||
			!strings.Contains(task.Path, "tail=50") ||
			!strings.Contains(task.Path, "release_id=rel_9") {
			t.Errorf("bad logs task: %s", task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"logs":"line1\nline2"}`)})
	}()
	rec = req("GET", "/v1/apps/acme/demo/logs?tail=50&release_id=rel_9", nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("line1")) {
		t.Fatalf("logs: %d %s", rec.Code, rec.Body)
	}

	// Rollback: synthesized daemon body carries canonical org + app.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "POST" || task.Path != "/v1/rollback" {
			t.Errorf("bad rollback task: %s %s", task.Method, task.Path)
		}
		var m map[string]string
		_ = json.Unmarshal(task.Body, &m)
		if m["org_id"] != "acme" || m["app_name"] != "demo" {
			t.Errorf("bad rollback body: %s", task.Body)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200, Body: []byte(`{"ok":true}`)})
	}()
	rec = req("POST", "/v1/apps/acme/demo/rollback", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback: %d %s", rec.Code, rec.Body)
	}

	// Canary: client weight passes through.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		var m map[string]any
		_ = json.Unmarshal(task.Body, &m)
		if m["canary_weight"] != float64(25) || m["app_name"] != "demo" {
			t.Errorf("bad canary body: %s", task.Body)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200, Body: []byte(`{"ok":true}`)})
	}()
	rec = req("POST", "/v1/apps/acme/demo/canary", map[string]int{"canary_weight": 25})
	if rec.Code != http.StatusOK {
		t.Fatalf("canary: %d %s", rec.Code, rec.Body)
	}

	// Visibility with id-form org → path canonicalizes to the tenant slug.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "PUT" || task.Path != "/v1/apps/acme/demo/visibility" {
			t.Errorf("bad visibility task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200, Body: []byte(`{"ok":true}`)})
	}()
	rec = req("PUT", "/v1/apps/"+org.ID+"/demo/visibility",
		map[string]string{"visibility": "private"})
	if rec.Code != http.StatusOK {
		t.Fatalf("visibility: %d %s", rec.Code, rec.Body)
	}

	// Share mint: daemon's once-only token response passes through verbatim.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "POST" || task.Path != "/v1/apps/acme/demo/shares" {
			t.Errorf("bad share task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"token":"sc_share_raw_once"}`)})
	}()
	rec = req("POST", "/v1/apps/acme/demo/shares", nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("sc_share_raw_once")) {
		t.Fatalf("share mint: %d %s", rec.Code, rec.Body)
	}

	// Share revoke: raw token body passes through.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "DELETE" || !bytes.Contains(task.Body, []byte("sc_share_raw_once")) {
			t.Errorf("bad revoke task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200, Body: []byte(`{"ok":true}`)})
	}()
	rec = req("DELETE", "/v1/apps/acme/demo/shares",
		map[string]string{"token": "sc_share_raw_once"})
	if rec.Code != http.StatusOK {
		t.Fatalf("share revoke: %d %s", rec.Code, rec.Body)
	}

	// Delete: query-style daemon path with canonical org.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "DELETE" ||
			!strings.HasPrefix(task.Path, "/v1/apps?") ||
			!strings.Contains(task.Path, "org_id=acme") ||
			!strings.Contains(task.Path, "app=demo") {
			t.Errorf("bad delete task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200, Body: []byte(`{"ok":true}`)})
	}()
	rec = req("DELETE", "/v1/apps/acme/demo", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}

	// Foreign account → 403 before any tunnel traffic.
	_, otherTok := store.CreateAccount("mallory@x.io")
	r = httptest.NewRequest("GET", "/v1/apps/acme/demo/status", nil)
	r.Header.Set("Authorization", "Bearer "+otherTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign status: %d", rec.Code)
	}

	// Snapshot restore → POST /v1/apps/{org}/{app}/restore, id-form org
	// canonicalized to the tenant slug in the daemon path.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "POST" || task.Path != "/v1/apps/acme/demo/restore" {
			t.Errorf("bad restore task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    []byte(`{"org_id":"acme","app_name":"demo","sha256":"abc"}`)})
	}()
	r = httptest.NewRequest("POST", "/v1/apps/"+org.ID+"/demo/restore", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"sha256"`)) {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}
}

// Settings relays: env-key names and scoped-token CRUD. Token scope is
// always forced to the resolved org — "*" admin escalation is impossible.
func TestSettingsRelays(t *testing.T) {
	store, h, _, token, org, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	daemonID := reg.Daemon.ID
	req := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		r := httptest.NewRequest(method, path, rdr)
		r.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// Env keys: path-scoped relay, verbatim names-only body.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "GET" || task.Path != "/v1/apps/acme/demo/env" {
			t.Errorf("bad env task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"env_keys":["DATABASE_URL","API_KEY"]}`)})
	}()
	rec := req("GET", "/v1/apps/acme/demo/env", nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("DATABASE_URL")) {
		t.Fatalf("env keys: %d %s", rec.Code, rec.Body)
	}

	// Token list: org_scope filter injected, admin "*" tokens excluded
	// daemon-side.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Path != "/v1/tokens?org_id=acme&org_scope=acme" {
			t.Errorf("bad tokens task: %s", task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"tokens":[{"id":"tok_1","org_scope":"acme"}]}`)})
	}()
	rec = req("GET", "/v1/tokens?org_id="+org.ID, nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("tok_1")) {
		t.Fatalf("tokens list: %d %s", rec.Code, rec.Body)
	}

	// Token mint: org_id resolves to the org name; org_scope is forced —
	// a client-supplied "*" must not survive.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "PUT" || task.Path != "/v1/tokens" {
			t.Errorf("bad mint task: %s %s", task.Method, task.Path)
		}
		var m map[string]any
		_ = json.Unmarshal(task.Body, &m)
		if m["org_scope"] != "acme" {
			t.Errorf("scope not forced to org: %v", m["org_scope"])
		}
		// org_id is forced to the canonical slug — the raw org UUID must
		// not leak, and the slug is what the daemon's scope check needs.
		if m["org_id"] != "acme" {
			t.Errorf("org_id not canonicalized to slug: %v", m["org_id"])
		}
		if m["app_scope"] != "demo" {
			t.Errorf("app_scope not preserved: %v", m)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"token":"sc_once","record":{"id":"tok_9"}}`)})
	}()
	rec = req("PUT", "/v1/tokens", map[string]any{
		"org_id": org.ID, "label": "ci", "app_scope": "demo",
		"org_scope": "*", // escalation attempt — must be overwritten
	})
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("sc_once")) {
		t.Fatalf("token mint: %d %s", rec.Code, rec.Body)
	}

	// Token revoke: org_scope proof appended so the daemon refuses
	// cross-org revocation.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "DELETE" ||
			!strings.HasPrefix(task.Path, "/v1/tokens?id=tok_9") ||
			!strings.Contains(task.Path, "org_scope=acme") {
			t.Errorf("bad revoke task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"revoked":"tok_9"}`)})
	}()
	rec = req("DELETE", "/v1/tokens?id=tok_9&org_id="+org.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("token revoke: %d %s", rec.Code, rec.Body)
	}

	// Missing org_id → 400 before any tunnel traffic.
	rec = req("GET", "/v1/tokens", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("tokens no org: %d", rec.Code)
	}
}

// Chunked source upload: PUT chunk, POST complete, DELETE abort all relay
// to the daemon's /v1/apps/{org}/{app}/source/chunks/* endpoints with the
// index/sha256 query params intact — without these routes every cloud
// deploy over the ~1MiB relay bound 404s.
func TestSourceChunkRelays(t *testing.T) {
	store, h, _, token, _, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	daemonID := reg.Daemon.ID
	raw := func(method, path string, body []byte, contentType string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// Chunk PUT: octet-stream body and ?index= query pass through.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "PUT" ||
			task.Path != "/v1/apps/acme/demo/source/chunks/up12345678?index=0" {
			t.Errorf("bad chunk task: %s %s", task.Method, task.Path)
		}
		if string(task.Body) != "chunkdata" {
			t.Errorf("chunk body not relayed: %q", task.Body)
		}
		if task.Headers["Content-Type"] != "application/octet-stream" {
			t.Errorf("chunk content-type: %v", task.Headers)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 204})
	}()
	rec := raw("PUT", "/v1/apps/acme/demo/source/chunks/up12345678?index=0",
		[]byte("chunkdata"), "application/octet-stream")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("chunk put: %d %s", rec.Code, rec.Body)
	}

	// Complete POST: /complete suffix and ?sha256= query preserved.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "POST" ||
			task.Path != "/v1/apps/acme/demo/source/chunks/up12345678/complete?sha256=abc123" {
			t.Errorf("bad complete task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    []byte(`{"source_ref":"sha256:abc","build_dir":"/x"}`)})
	}()
	rec = raw("POST", "/v1/apps/acme/demo/source/chunks/up12345678/complete?sha256=abc123",
		[]byte(`{}`), "application/json")
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("source_ref")) {
		t.Fatalf("chunk complete: %d %s", rec.Code, rec.Body)
	}

	// Abort DELETE: no body, path relayed verbatim.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "DELETE" ||
			task.Path != "/v1/apps/acme/demo/source/chunks/up12345678" {
			t.Errorf("bad abort task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 204})
	}()
	rec = raw("DELETE", "/v1/apps/acme/demo/source/chunks/up12345678", nil, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("chunk abort: %d %s", rec.Code, rec.Body)
	}
}

// Budget-cap set and metrics relay: cap goes to /v1/meter with delta_usd
// stripped; metrics pass the org filter through to the daemon.
func TestBudgetAndMetricsRelays(t *testing.T) {
	store, h, _, token, org, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	daemonID := reg.Daemon.ID
	req := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		r := httptest.NewRequest(method, path, rdr)
		r.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// Cap set → /v1/meter, org canonicalized, delta_usd never forwarded.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "POST" || task.Path != "/v1/meter" {
			t.Errorf("bad budget task: %s %s", task.Method, task.Path)
		}
		var m map[string]any
		_ = json.Unmarshal(task.Body, &m)
		if m["org_id"] != "acme" || m["app_name"] != "demo" ||
			m["max_monthly_usd"] != float64(25) {
			t.Errorf("bad budget body: %s", task.Body)
		}
		if _, has := m["delta_usd"]; has {
			t.Errorf("delta_usd leaked: %s", task.Body)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"max_monthly_usd":25}`)})
	}()
	rec := req("POST", "/v1/apps/"+org.ID+"/demo/budget",
		map[string]any{"max_monthly_usd": 25, "delta_usd": 999})
	if rec.Code != http.StatusOK {
		t.Fatalf("budget set: %d %s", rec.Code, rec.Body)
	}

	// Non-positive cap → 400 before relay.
	rec = req("POST", "/v1/apps/acme/demo/budget",
		map[string]any{"max_monthly_usd": 0})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("zero cap: %d", rec.Code)
	}

	// Metrics: org filter injected into the daemon query; text verbatim.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "GET" || task.Path != "/metrics?org_id=acme" {
			t.Errorf("bad metrics task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Headers: map[string]string{"Content-Type": "text/plain"},
			Body:    []byte("smallcloud_apps_total 1\n")})
	}()
	rec = req("GET", "/v1/metrics?org_id="+org.ID, nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("smallcloud_apps_total")) {
		t.Fatalf("metrics: %d %s", rec.Code, rec.Body)
	}

	// Missing org_id → 400.
	rec = req("GET", "/v1/metrics", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("metrics no org: %d", rec.Code)
	}
}

func TestAppsListRelay(t *testing.T) {
	store, h, _, token, org, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	daemonID := reg.Daemon.ID
	req := func(method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// Unauthed → 401.
	r := httptest.NewRequest("GET", "/v1/apps?org_id=acme", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthed: %d", rec.Code)
	}
	// Missing org_id → 400.
	if rec := req("GET", "/v1/apps"); rec.Code != http.StatusBadRequest {
		t.Fatalf("no org: %d", rec.Code)
	}
	// Id-form org resolves to the same daemon path — the relay token's
	// OrgScope does the tenant filtering daemon-side.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "GET" || task.Path != "/v1/apps" {
			t.Errorf("bad apps task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body: []byte(`{"apps":[{"org_id":"acme","app_name":"demo",` +
				`"budget":{"current_usd":3.5,"max_monthly_usd":25,"halted":true}}]}`)})
	}()
	rec = req("GET", "/v1/apps?org_id="+org.ID)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"halted":true`)) {
		t.Fatalf("apps list: %d %s", rec.Code, rec.Body)
	}
}

func answerTaskInner(t *testing.T, store *Store, daemonID string) TunnelTask {
	t.Helper()
	for i := 0; i < 200; i++ {
		if task := store.Poll(daemonID, 50*time.Millisecond); task != nil {
			return *task
		}
	}
	t.Error("task never reached tunnel queue")
	return TunnelTask{}
}

// Deploying with the org_* id (rather than the org name) in the toml
// must canonicalize to org.Name before relaying — the daemon-side
// tenant slug and the relay token's scope both key on the name.
func TestDeployCanonicalizesOrgIDForm(t *testing.T) {
	store, h, _, token, org, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	done := make(chan []byte, 1)
	go func() {
		for i := 0; i < 200; i++ {
			if task := store.Poll(reg.Daemon.ID, 50*time.Millisecond); task != nil {
				done <- task.Body
				_ = store.Resolve(reg.Daemon.ID, TunnelResult{
					ID: task.ID, Status: 200,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body:    []byte(`{"url":"u"}`),
				})
				return
			}
		}
	}()

	// config.app.org_id carries the org_* id, not the name.
	body := `{"config":{"app":{"org_id":"` + org.ID + `","name":"demo"}},"release_id":"v1"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/deploy", bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy by id: %d %s", rec.Code, rec.Body)
	}
	got := <-done
	var m map[string]any
	if err := json.Unmarshal(got, &m); err != nil {
		t.Fatalf("task body not json: %v", err)
	}
	app := m["config"].(map[string]any)["app"].(map[string]any)
	if app["org_id"] != "acme" {
		t.Fatalf("expected canonical org acme, got %v", app["org_id"])
	}
}

// The same canonicalization applies to the source-upload path segment.
func TestUploadCanonicalizesOrgIDForm(t *testing.T) {
	store, h, _, token, org, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	done := make(chan string, 1)
	go func() {
		for i := 0; i < 200; i++ {
			if task := store.Poll(reg.Daemon.ID, 50*time.Millisecond); task != nil {
				done <- task.Path
				_ = store.Resolve(reg.Daemon.ID, TunnelResult{
					ID: task.ID, Status: 200,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body:    []byte(`{"source_ref":"sha256:x"}`),
				})
				return
			}
		}
	}()
	req := httptest.NewRequest(http.MethodPut, "/v1/apps/"+org.ID+"/demo/source", bytes.NewReader([]byte("tar")))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload by id: %d %s", rec.Code, rec.Body)
	}
	if got := <-done; got != "/v1/apps/acme/demo/source" {
		t.Fatalf("expected canonical path, got %s", got)
	}
}

func TestWebhookRelayVerbatim(t *testing.T) {
	store, h, _, _, _, reg := linkedFixture(t)
	store.TrackBinding(reg.Daemon.ID, "acme/app-repo", "add", "p1")

	payload := `{"repository":{"full_name":"acme/app-repo"},"ref":"refs/heads/main"}`
	go func() {
		for i := 0; i < 200; i++ {
			if task := store.Poll(reg.Daemon.ID, 50*time.Millisecond); task != nil {
				if task.Path != "/webhooks/github" {
					t.Errorf("wrong path: %s", task.Path)
				}
				if task.Headers["X-Hub-Signature-256"] != "sha256=abc" ||
					task.Headers["X-GitHub-Event"] != "push" {
					t.Errorf("headers not verbatim: %v", task.Headers)
				}
				if !bytes.Equal(task.Body, []byte(payload)) {
					t.Errorf("body not verbatim")
				}
				_ = store.Resolve(reg.Daemon.ID, TunnelResult{
					ID: task.ID, Status: 202,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body:    []byte(`{"outcome":"deploy"}`),
				})
				return
			}
		}
		t.Error("webhook task never reached tunnel queue")
	}()

	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/github", bytes.NewReader([]byte(payload)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Hub-Signature-256", "sha256=abc")
	req.Header.Set("X-GitHub-Event", "push")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("webhook relay: %d %s", rec.Code, rec.Body)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"outcome":"deploy"`)) {
		t.Fatalf("webhook body: %s", rec.Body)
	}
}

func TestWebhookUnboundRepo(t *testing.T) {
	_, h, _, _, _, _ := linkedFixture(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/github",
		bytes.NewReader([]byte(`{"repository":{"full_name":"nobody/repo"}}`)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", rec.Code)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("unbound_repo")) {
		t.Fatalf("body: %s", rec.Body)
	}
}

func TestTunnelEventsDriveRepoIndex(t *testing.T) {
	store, h, _, _, _, reg := linkedFixture(t)
	auth := "Bearer " + reg.Daemon.ID + ":" + reg.Secret

	body, _ := json.Marshal(map[string]string{
		"kind": "binding", "repo": "acme/repo", "action": "add",
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/tunnel/events", bytes.NewReader(body))
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("events: %d", rec.Code)
	}
	if d := store.DaemonForRepo("acme/repo"); d == nil || d.ID != reg.Daemon.ID {
		t.Fatal("repo index not populated")
	}

	body, _ = json.Marshal(map[string]string{
		"kind": "binding", "repo": "acme/repo", "action": "remove",
	})
	req = httptest.NewRequest(http.MethodPost, "/v1/tunnel/events", bytes.NewReader(body))
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("remove event: %d", rec.Code)
	}
	if store.DaemonForRepo("acme/repo") != nil {
		t.Fatal("repo index not cleared")
	}
}

func TestBindingsSnapshotReplacesDaemonEntries(t *testing.T) {
	store, h, _, _, _, reg := linkedFixture(t)
	auth := "Bearer " + reg.Daemon.ID + ":" + reg.Secret

	store.TrackBinding(reg.Daemon.ID, "acme/stale", "add", "p1")
	store.TrackBinding(reg.Daemon.ID, "acme/keep", "add", "p1")

	body, _ := json.Marshal(map[string]any{
		"kind": "bindings_snapshot", "repos": []string{"acme/keep", "acme/new"},
		"proofs": map[string]string{"acme/keep": "pk", "acme/new": "pk"},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/tunnel/events", bytes.NewReader(body))
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("snapshot: %d", rec.Code)
	}

	if d := store.DaemonForRepo("acme/stale"); d != nil {
		t.Fatal("stale entry survived snapshot")
	}
	for _, repo := range []string{"acme/keep", "acme/new"} {
		if d := store.DaemonForRepo(repo); d == nil || d.ID != reg.Daemon.ID {
			t.Fatalf("%s not indexed to daemon", repo)
		}
	}
	// Snapshot-reported proofs make the claims webhook-eligible.
	if got := len(store.DaemonCandidatesForRepo("acme/new")); got != 1 {
		t.Fatalf("snapshot proof not stored: %d candidates", got)
	}
}

func stripeSig(body []byte, secret string, ts int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return "t=" + strconv.FormatInt(ts, 10) + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

func TestStripeWebhookLifecycle(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	srv := NewServer(store)
	srv.SetStripeSecret("whsec_test")
	h := srv.Handler()

	orgID := "org_1"
	payload := `{"type":"customer.subscription.created","data":{"object":{"id":"sub_1","customer":"cus_1","status":"active","metadata":{"org_id":"` + orgID + `"}}}}`
	sig := stripeSig([]byte(payload), "whsec_test", time.Now().Unix())

	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe", bytes.NewReader([]byte(payload)))
	req.Header.Set("Stripe-Signature", sig)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("stripe webhook: %d %s", rec.Code, rec.Body)
	}
	sub := store.SubscriptionFor(orgID)
	if sub == nil || sub.Status != "active" || sub.StripeSubID != "sub_1" {
		t.Fatalf("sub not recorded: %+v", sub)
	}

	// Tampered body → 401.
	req = httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe", bytes.NewReader([]byte(payload+"x")))
	req.Header.Set("Stripe-Signature", sig)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered: %d", rec.Code)
	}

	// Expired timestamp → 401.
	stale := stripeSig([]byte(payload), "whsec_test", time.Now().Unix()-600)
	req = httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe", bytes.NewReader([]byte(payload)))
	req.Header.Set("Stripe-Signature", stale)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale: %d", rec.Code)
	}

	// Cancellation flips to canceled → blocks deploys.
	payload = `{"type":"customer.subscription.deleted","data":{"object":{"id":"sub_1","customer":"cus_1","metadata":{"org_id":"` + orgID + `"}}}}`
	req = httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe", bytes.NewReader([]byte(payload)))
	req.Header.Set("Stripe-Signature", stripeSig([]byte(payload), "whsec_test", time.Now().Unix()))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if !store.SubscriptionBlocks(orgID) {
		t.Fatal("canceled sub should block deploys")
	}
}

func TestDeployBlockedBySubscription(t *testing.T) {
	store, h, _, token, org, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	store.UpsertSubscription(org.ID, Subscription{Status: "canceled", Plan: "app_monthly"})

	body := `{"config":{"app":{"org_id":"acme","name":"demo"}},"release_id":"v1"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/deploy", bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402, got %d: %s", rec.Code, rec.Body)
	}
}

func TestMeteringIngress(t *testing.T) {
	store, h, _, _, org, reg := linkedFixture(t)
	auth := "Bearer " + reg.Daemon.ID + ":" + reg.Secret

	body, _ := json.Marshal(map[string]any{
		"kind": "metering",
		"extra": map[string]string{
			"org": "acme", "app": "demo", "delta_usd": "0.42", "month": "2026-11",
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/tunnel/events", bytes.NewReader(body))
	req.Header.Set("Authorization", auth)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("metering event: %d", rec.Code)
	}
	got := store.MeteringFor(org.ID)
	if len(got) != 1 || got[0].DeltaUSD != 0.42 || got[0].Month != "2026-11" {
		t.Fatalf("metering: %+v", got)
	}
}

func TestMeteringCumulativeUpsert(t *testing.T) {
	store, h, _, _, org, reg := linkedFixture(t)
	auth := "Bearer " + reg.Daemon.ID + ":" + reg.Secret

	send := func(extra map[string]string) {
		body, _ := json.Marshal(map[string]any{"kind": "metering", "extra": extra})
		req := httptest.NewRequest(http.MethodPost, "/v1/tunnel/events", bytes.NewReader(body))
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("metering event: %d", rec.Code)
		}
	}

	// Legacy delta report, then cumulative reports for the same month —
	// the total supersedes the delta row and further totals upsert in place.
	send(map[string]string{"app": "demo", "delta_usd": "0.42", "month": "2026-11"})
	send(map[string]string{"app": "demo", "total_usd": "1.10", "month": "2026-11"})
	send(map[string]string{"app": "demo", "total_usd": "1.55", "month": "2026-11"})

	got := store.MeteringFor(org.ID)
	if len(got) != 1 || got[0].DeltaUSD != 1.55 || got[0].Month != "2026-11" {
		t.Fatalf("cumulative metering: %+v", got)
	}

	// A different month accumulates independently.
	send(map[string]string{"app": "demo", "total_usd": "0.05", "month": "2026-12"})
	if got := store.MeteringFor(org.ID); len(got) != 2 {
		t.Fatalf("months should track independently: %+v", got)
	}
}

func testManagedStorage() *ManagedStorage {
	return &ManagedStorage{
		Bucket: "test-replicas", Region: "eu-west-1",
		Endpoint: "https://s3.example.com", AccessKey: "AKIATEST", SecretKey: "s3cr3t",
	}
}

func TestDaemonBucketProvisioning(t *testing.T) {
	store, h, _, _, org, reg := linkedFixture(t)
	auth := "Bearer " + reg.Daemon.ID + ":" + reg.Secret

	// No storage backend configured → honest 404, no placeholder creds.
	req := httptest.NewRequest(http.MethodGet, "/v1/daemons/bucket", nil)
	req.Header.Set("Authorization", auth)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unconfigured bucket: %d %s", rec.Code, rec.Body)
	}

	// Configured backend but linked (customer-controlled) daemon and no
	// shared-creds opt-in → 404: bucket-wide S3 creds must not leak to
	// a tenant that can read every org's replica prefix.
	srv2 := NewServer(store)
	srv2.SetManagedStorage(testManagedStorage())
	h2 := srv2.Handler()
	req = httptest.NewRequest(http.MethodGet, "/v1/daemons/bucket", nil)
	req.Header.Set("Authorization", auth)
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("linked bucket without opt-in: %d %s", rec.Code, rec.Body)
	}

	// Explicit operator opt-in → linked daemon may pull the shared creds.
	srv2.SetSharedBucketCreds(true)
	req = httptest.NewRequest(http.MethodGet, "/v1/daemons/bucket", nil)
	req.Header.Set("Authorization", auth)
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bucket: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Bucket  ManagedBucket `json:"bucket"`
		OrgName string        `json:"org_name"`
		URLTmpl string        `json:"replica_url_template"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&out)
	if out.Bucket.Bucket != "test-replicas" || out.Bucket.AccessKey != "AKIATEST" ||
		out.Bucket.Endpoint != "https://s3.example.com" || out.OrgName != "acme" {
		t.Fatalf("bucket: %+v", out)
	}
	if !strings.HasPrefix(out.URLTmpl, "s3://test-replicas/acme/{app}?") ||
		!strings.Contains(out.URLTmpl, "endpoint=https%3A%2F%2Fs3.example.com") ||
		!strings.Contains(out.URLTmpl, "region=eu-west-1") {
		t.Fatalf("template: %s", out.URLTmpl)
	}

	// Second call returns the same provisioned bucket.
	req = httptest.NewRequest(http.MethodGet, "/v1/daemons/bucket", nil)
	req.Header.Set("Authorization", auth)
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, req)
	var out2 struct {
		Bucket ManagedBucket `json:"bucket"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&out2)
	if out2.Bucket.AccessKey != out.Bucket.AccessKey {
		t.Fatal("bucket re-minted instead of reused")
	}

	// Hosted-compute orgs are operator-run — they may pull the shared
	// creds even without the linked-daemon opt-in.
	srv3 := NewServer(store)
	srv3.SetManagedStorage(testManagedStorage())
	h3 := srv3.Handler()
	hostedOrg, _ := store.CreateOrg(org.AccountID, "hosted-acme", "hosted")
	hostedLink, _ := store.CreateLink(hostedOrg.ID)
	hostedReg, err := store.RegisterDaemon(hostedLink.Code, "hosted-node")
	if err != nil {
		t.Fatalf("hosted register: %v", err)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/daemons/bucket", nil)
	req.Header.Set("Authorization", "Bearer "+hostedReg.Daemon.ID+":"+hostedReg.Secret)
	rec = httptest.NewRecorder()
	h3.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("hosted bucket: %d %s", rec.Code, rec.Body)
	}
}

func TestHostedDeployGated(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	srv := NewServer(store)
	h := srv.Handler()
	acct, token := store.CreateAccount("dev@x.io")
	org, _ := store.CreateOrg(acct.ID, "hosted-org", "hosted")
	link, _ := store.CreateLink(org.ID)
	reg, _ := store.RegisterDaemon(link.Code, "worker-1")
	if reg.Daemon.Role != "worker" {
		t.Fatalf("hosted org daemon should be role=worker, got %q", reg.Daemon.Role)
	}
	store.NoteSeen(reg.Daemon.ID)

	body := `{"config":{"app":{"org_id":"hosted-org","name":"demo"}},"release_id":"v1"}`

	// Gate closed → 501.
	req := httptest.NewRequest(http.MethodPost, "/v1/deploy", bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501 gated, got %d: %s", rec.Code, rec.Body)
	}

	// Gate open → relayed to the worker daemon.
	srv.SetHostedEnabled(true)
	go func() {
		for i := 0; i < 200; i++ {
			if task := store.Poll(reg.Daemon.ID, 50*time.Millisecond); task != nil {
				_ = store.Resolve(reg.Daemon.ID, TunnelResult{
					ID: task.ID, Status: 200,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body:    []byte(`{"url":"https://demo.hosted-org.example.com"}`),
				})
				return
			}
		}
	}()
	req = httptest.NewRequest(http.MethodPost, "/v1/deploy", bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("hosted deploy: %d %s", rec.Code, rec.Body)
	}

	// Placement recorded on the worker.
	p := store.PlacementFor(org.ID, "demo")
	if p == nil || p.DaemonID != reg.Daemon.ID || p.Role != "worker" || p.ReleaseID != "v1" {
		t.Fatalf("placement: %+v", p)
	}
}

func TestWorkerLinkEndpoint(t *testing.T) {
	store, h, acct, token, org, _ := linkedFixture(t)

	// Linked org → not a hosted worker target.
	req := httptest.NewRequest(http.MethodPost, "/v1/orgs/"+org.ID+"/worker-link", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("linked org worker-link: %d", rec.Code)
	}

	// Hosted org → mint link, register → role=worker.
	hosted, _ := store.CreateOrg(acct.ID, "hosted-org", "hosted")
	req = httptest.NewRequest(http.MethodPost, "/v1/orgs/"+hosted.ID+"/worker-link", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("worker-link: %d %s", rec.Code, rec.Body)
	}
	var wl Link
	_ = json.NewDecoder(rec.Body).Decode(&wl)
	reg, _ := store.RegisterDaemon(wl.Code, "worker-2")
	if reg.Daemon.Role != "worker" {
		t.Fatalf("role: %q", reg.Daemon.Role)
	}

	// Wrong account → 403.
	_, otherTok := store.CreateAccount("other@x.io")
	req = httptest.NewRequest(http.MethodPost, "/v1/orgs/"+hosted.ID+"/worker-link", nil)
	req.Header.Set("Authorization", "Bearer "+otherTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec.Code)
	}
}

func TestConsoleAndOrgsSurface(t *testing.T) {
	store, h, _, token, _, _ := linkedFixture(t)

	// Console serves HTML unauthenticated (it auths via token in JS).
	req := httptest.NewRequest(http.MethodGet, "/console", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("SmallCloud")) {
		t.Fatalf("console: %d", rec.Code)
	}

	// Orgs list is account-authed and scoped.
	req = httptest.NewRequest(http.MethodGet, "/v1/orgs", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("orgs unauth: %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/orgs", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("orgs: %d", rec.Code)
	}
	var out struct {
		Orgs []Org `json:"orgs"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&out)
	if len(out.Orgs) != 1 || out.Orgs[0].Name != "acme" {
		t.Fatalf("orgs: %+v", out.Orgs)
	}

	// Other account sees nothing.
	_, otherTok := store.CreateAccount("other@x.io")
	req = httptest.NewRequest(http.MethodGet, "/v1/orgs", nil)
	req.Header.Set("Authorization", "Bearer "+otherTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	_ = json.NewDecoder(rec.Body).Decode(&out)
	if len(out.Orgs) != 0 {
		t.Fatalf("cross-account leak: %+v", out.Orgs)
	}
}

func TestStorePersistenceRoundTrip(t *testing.T) {
	path := t.TempDir() + "/state.json"

	s1 := NewStore(path)
	acct, _ := s1.CreateAccount("a@x.io")
	org, err := s1.CreateOrg(acct.ID, "acme", "linked")
	if err != nil {
		t.Fatalf("org: %v", err)
	}
	link, err := s1.CreateLink(org.ID)
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	reg, err := s1.RegisterDaemon(link.Code, "prod-1")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	s1.TrackBinding(reg.Daemon.ID, "acme/app", "add", "p1")
	s1.UpsertSubscription(org.ID, Subscription{OrgID: org.ID, Status: "active"})
	s1.RecordMetering(org.ID, "app", "2025-01", 1.25)
	s1.ProvisionBucket(org.ID, testManagedStorage())
	s1.RecordPlacement(Placement{OrgID: org.ID, AppName: "app", DaemonID: reg.Daemon.ID, Role: "byo"})

	// New store over the same path sees everything.
	s2 := NewStore(path)
	if s2.OrgByID(org.ID) == nil || s2.OrgByID(org.ID).Name != "acme" {
		t.Fatal("org not persisted")
	}
	if s2.DaemonByID(reg.Daemon.ID) == nil {
		t.Fatal("daemon not persisted")
	}
	// Link code consumed at register — must stay consumed across restart.
	if _, err := s2.RegisterDaemon(link.Code, "again"); err != ErrPairingExpired {
		t.Fatalf("reused link code: %v", err)
	}
	// Daemon credential still authenticates.
	if _, err := s2.Authenticate(reg.Daemon.ID, reg.Secret); err != nil {
		t.Fatalf("daemon auth after reload: %v", err)
	}
	if s2.DaemonForRepo("acme/app") == nil {
		t.Fatal("repo index not persisted")
	}
	if sub := s2.SubscriptionFor(org.ID); sub == nil || sub.Status != "active" {
		t.Fatal("subscription not persisted")
	}
	if m := s2.MeteringFor(org.ID); len(m) != 1 || m[0].DeltaUSD != 1.25 {
		t.Fatal("metering not persisted")
	}
	if s2.BucketFor(org.ID) == nil {
		t.Fatal("bucket not persisted")
	}
	if s2.PlacementFor(org.ID, "app") == nil {
		t.Fatal("placement not persisted")
	}
}

func TestBillingCheckoutFlow(t *testing.T) {
	store, h, _, token, org, _ := linkedFixture(t)
	orgID := org.ID

	// Unconfigured → 501.
	req := httptest.NewRequest(http.MethodPost, "/v1/billing/checkout",
		strings.NewReader(`{"org_id":"acme"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("unconfigured checkout: %d", rec.Code)
	}

	// Stub Stripe API.
	var gotForm url.Values
	stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/checkout/sessions" {
			t.Fatalf("stripe path: %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sk_test_x" {
			t.Fatalf("stripe auth: %s", r.Header.Get("Authorization"))
		}
		if r.Header.Get("Idempotency-Key") == "" {
			t.Fatal("missing idempotency key")
		}
		body, _ := io.ReadAll(r.Body)
		gotForm, _ = url.ParseQuery(string(body))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"url":"https://checkout.stripe.com/c/pay/cs_test_123"}`)
	}))
	defer stripe.Close()

	srv := NewServer(store)
	srv.SetStripeCheckout(StripeCheckout{
		SecretKey: "sk_test_x", PriceID: "price_5mo",
		PublicURL: "https://cp.example.com", APIBase: stripe.URL,
	})
	h = srv.Handler()

	req = httptest.NewRequest(http.MethodPost, "/v1/billing/checkout",
		strings.NewReader(`{"org_id":"acme"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		CheckoutURL string `json:"checkout_url"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&out)
	if out.CheckoutURL != "https://checkout.stripe.com/c/pay/cs_test_123" {
		t.Fatalf("url: %s", out.CheckoutURL)
	}
	// The webhook's org resolution depends on this metadata.
	if gotForm.Get("subscription_data[metadata][org_id]") != orgID {
		t.Fatalf("org metadata: %s", gotForm.Get("subscription_data[metadata][org_id]"))
	}
	if gotForm.Get("mode") != "subscription" || gotForm.Get("line_items[0][price]") != "price_5mo" {
		t.Fatalf("form: %v", gotForm)
	}
	// Unauthenticated → 401; foreign account → 403.
	req = httptest.NewRequest(http.MethodPost, "/v1/billing/checkout",
		strings.NewReader(`{"org_id":"acme"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth checkout: %d", rec.Code)
	}
}

func TestPreviewDeployRelay(t *testing.T) {
	store, h, _, token, _, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)

	body := `{"org_id":"acme","app_name":"demo","release_id":"v2","config":{"app":{"org_id":"acme","name":"demo"}}}`

	// Unauthenticated → 401.
	req := httptest.NewRequest(http.MethodPost, "/v1/preview", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	go func() {
		for i := 0; i < 200; i++ {
			if task := store.Poll(reg.Daemon.ID, 50*time.Millisecond); task != nil {
				if task.Path != "/v1/preview" {
					t.Errorf("bad path %q", task.Path)
				}
				_ = store.Resolve(reg.Daemon.ID, TunnelResult{
					ID: task.ID, Status: 200,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body:    []byte(`{"preview_id":"prev-1","url":"https://pr-7.demo.acme.example.com"}`),
				})
				return
			}
		}
		t.Error("preview task never reached tunnel queue")
	}()

	req = httptest.NewRequest(http.MethodPost, "/v1/preview", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("pr-7.demo")) {
		t.Fatalf("preview body: %s", rec.Body)
	}
}

func TestOrgForAccountResolvesIDAndName(t *testing.T) {
	store := NewStore("")
	acct, _ := store.CreateAccount("a@x.io")
	other, _ := store.CreateAccount("b@x.io")
	org, err := store.CreateOrg(acct.ID, "acme", "linked")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := store.OrgForAccount(acct.ID, org.ID); got == nil || got.ID != org.ID {
		t.Fatal("id lookup failed")
	}
	if got := store.OrgForAccount(acct.ID, "acme"); got == nil || got.ID != org.ID {
		t.Fatal("name lookup failed")
	}
	if got := store.OrgForAccount(other.ID, org.ID); got != nil {
		t.Fatal("cross-account id lookup must fail")
	}
	if got := store.OrgForAccount(other.ID, "acme"); got != nil {
		t.Fatal("cross-account name lookup must fail")
	}
	if got := store.OrgForAccount(acct.ID, "nonexistent"); got != nil {
		t.Fatal("unknown ref must fail")
	}
}

func TestOrgNameUniquePerAccount(t *testing.T) {
	store := NewStore("")
	acct, _ := store.CreateAccount("a@x.io")
	other, _ := store.CreateAccount("b@x.io")
	if _, err := store.CreateOrg(acct.ID, "acme", "linked"); err != nil {
		t.Fatalf("first create: %v", err)
	}
	if _, err := store.CreateOrg(acct.ID, "acme", "linked"); err == nil {
		t.Fatal("duplicate name in same account should fail")
	}
	if _, err := store.CreateOrg(other.ID, "acme", "linked"); err != nil {
		t.Fatalf("same name across accounts must be allowed: %v", err)
	}
}

// Alert-rule relays: org_id canonicalizes to the tenant slug on every
// verb; rule bodies pass through with org rewritten.
func TestAlertRelays(t *testing.T) {
	store, h, _, token, org, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	daemonID := reg.Daemon.ID
	req := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		r := httptest.NewRequest(method, path, rdr)
		r.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// List: org_id query carries the canonical slug.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "GET" || task.Path != "/v1/alerts?org_id=acme" {
			t.Errorf("bad alerts list task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"alerts":[{"id":"al_1","org_id":"acme","metric":"budget_spend_usd","op":"gte","threshold":50,"severity":"warning","enabled":true,"firing":true,"value":60}]}`)})
	}()
	rec := req("GET", "/v1/alerts?org_id="+org.ID, nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("al_1")) {
		t.Fatalf("alerts list: %d %s", rec.Code, rec.Body)
	}

	// Put: org_id in body resolves id-form → slug; other fields pass through.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "POST" || task.Path != "/v1/alerts" {
			t.Errorf("bad alert put task: %s %s", task.Method, task.Path)
		}
		var m map[string]any
		_ = json.Unmarshal(task.Body, &m)
		if m["org_id"] != "acme" {
			t.Errorf("org_id not canonicalized: %v", m["org_id"])
		}
		if m["metric"] != "budget_spend_pct" || m["app_name"] != "demo" {
			t.Errorf("rule fields lost: %s", task.Body)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"id":"al_2","org_id":"acme","metric":"budget_spend_pct","op":"gte","threshold":80,"severity":"critical","enabled":true}`)})
	}()
	rec = req("POST", "/v1/alerts", map[string]any{
		"org_id": org.ID, "app_name": "demo", "metric": "budget_spend_pct",
		"op": "gte", "threshold": 80, "severity": "critical", "enabled": true,
	})
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("al_2")) {
		t.Fatalf("alert put: %d %s", rec.Code, rec.Body)
	}

	// Delete: org + id query params reach the daemon.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "DELETE" ||
			!strings.HasPrefix(task.Path, "/v1/alerts?org_id=acme&id=al_2") {
			t.Errorf("bad alert delete task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"deleted":true}`)})
	}()
	rec = req("DELETE", "/v1/alerts?org_id="+org.ID+"&id=al_2", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("alert delete: %d %s", rec.Code, rec.Body)
	}

	// Missing org_id → 400 on all verbs before any tunnel traffic.
	for _, tc := range []struct{ m, p string }{
		{"GET", "/v1/alerts"},
		{"DELETE", "/v1/alerts?id=al_2"},
	} {
		if rec := req(tc.m, tc.p, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s %s: expected 400, got %d", tc.m, tc.p, rec.Code)
		}
	}
	if rec := req("POST", "/v1/alerts", map[string]any{"metric": "budget_spend_usd"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("POST no org_id: expected 400, got %d", rec.Code)
	}
}

// Managed-secret write/reveal relays: PUT/DELETE pass the body verbatim
// to the app-scoped daemon route; reveal is a POST with no body.
func TestEnvWriteRelays(t *testing.T) {
	store, h, _, token, _, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	daemonID := reg.Daemon.ID
	req := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		r := httptest.NewRequest(method, path, rdr)
		r.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "PUT" || task.Path != "/v1/apps/acme/demo/env" {
			t.Errorf("bad env PUT task: %s %s", task.Method, task.Path)
		}
		var m map[string]any
		_ = json.Unmarshal(task.Body, &m)
		env, _ := m["env"].(map[string]any)
		if env["API_KEY"] != "s3cr3t" {
			t.Errorf("env body not forwarded: %s", task.Body)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"env_keys":["API_KEY"]}`)})
	}()
	rec := req("PUT", "/v1/apps/acme/demo/env",
		map[string]any{"env": map[string]string{"API_KEY": "s3cr3t"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("env PUT: %d %s", rec.Code, rec.Body)
	}

	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "DELETE" || task.Path != "/v1/apps/acme/demo/env" {
			t.Errorf("bad env DELETE task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"env_keys":[]}`)})
	}()
	rec = req("DELETE", "/v1/apps/acme/demo/env",
		map[string]any{"unset": []string{"API_KEY"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("env DELETE: %d %s", rec.Code, rec.Body)
	}

	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "POST" || task.Path != "/v1/apps/acme/demo/env/reveal" {
			t.Errorf("bad reveal task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"env":{"API_KEY":"s3cr3t"}}`)})
	}()
	rec = req("POST", "/v1/apps/acme/demo/env/reveal", nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("s3cr3t")) {
		t.Fatalf("env reveal: %d %s", rec.Code, rec.Body)
	}
}

// GitOps binding relays: org_id canonicalizes to the tenant slug; delete
// carries the org proof so the daemon can refuse cross-tenant unbinds.
func TestBindingRelays(t *testing.T) {
	store, h, _, token, org, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	daemonID := reg.Daemon.ID
	req := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		r := httptest.NewRequest(method, path, rdr)
		r.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// List: org filter reaches the daemon.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "GET" || task.Path != "/v1/bindings?org_id=acme" {
			t.Errorf("bad bindings list task: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"bindings":[{"repo":"acme/web","org_id":"acme","app_name":"demo","branch":"main"}]}`)})
	}()
	rec := req("GET", "/v1/bindings?org_id="+org.ID, nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("acme/web")) {
		t.Fatalf("bindings list: %d %s", rec.Code, rec.Body)
	}

	// Put: body org_id (id-form) canonicalizes to slug; repo/app/branch pass.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "PUT" || task.Path != "/v1/bindings" {
			t.Errorf("bad binding put task: %s %s", task.Method, task.Path)
		}
		var m map[string]any
		_ = json.Unmarshal(task.Body, &m)
		if m["org_id"] != "acme" || m["repo"] != "acme/web" || m["app_name"] != "demo" || m["branch"] != "main" {
			t.Errorf("binding fields wrong: %s", task.Body)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"repo":"acme/web","org_id":"acme","app_name":"demo","branch":"main"}`)})
	}()
	rec = req("PUT", "/v1/bindings", map[string]any{
		"org_id": org.ID, "repo": "acme/web", "app_name": "demo", "branch": "main",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("binding put: %d %s", rec.Code, rec.Body)
	}

	// Delete: repo + org proof reach the daemon.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		want := "/v1/bindings?repo=acme%2Fweb&org_id=acme"
		if task.Method != "DELETE" || task.Path != want {
			t.Errorf("bad binding delete task: %s %s (want %s)", task.Method, task.Path, want)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"deleted":"acme/web"}`)})
	}()
	rec = req("DELETE", "/v1/bindings?org_id="+org.ID+"&repo=acme/web", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("binding delete: %d %s", rec.Code, rec.Body)
	}

	// Missing org_id/repo → 400 before tunnel traffic.
	if rec := req("GET", "/v1/bindings", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bindings list no org: %d", rec.Code)
	}
	if rec := req("DELETE", "/v1/bindings?org_id="+org.ID, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("binding delete no repo: %d", rec.Code)
	}
}

// App-scoped preview relays: list/create/delete synthesize canonical
// daemon params from the {org}/{app} path.
func TestAppPreviewRelays(t *testing.T) {
	store, h, _, token, org, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	daemonID := reg.Daemon.ID
	req := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		r := httptest.NewRequest(method, path, rdr)
		r.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	base := "/v1/apps/" + org.ID + "/demo/previews"

	// List.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		want := "/v1/previews?org_id=acme&app_name=demo"
		if task.Method != "GET" || task.Path != want {
			t.Errorf("bad previews list task: %s %s (want %s)", task.Method, task.Path, want)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"previews":[{"preview_id":"p1","slug":"demo-p1","url":"https://demo-p1.preview.x","expires_at":"2026-01-01T00:00:00Z"}]}`)})
	}()
	rec := req("GET", base, nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("demo-p1")) {
		t.Fatalf("previews list: %d %s", rec.Code, rec.Body)
	}

	// Create: org/app injected; client fields (release_id, ttl) pass through.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "POST" || task.Path != "/v1/preview" {
			t.Errorf("bad preview create task: %s %s", task.Method, task.Path)
		}
		var m map[string]any
		_ = json.Unmarshal(task.Body, &m)
		if m["org_id"] != "acme" || m["app_name"] != "demo" || m["release_id"] != "v2" {
			t.Errorf("preview body wrong: %s", task.Body)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"preview_id":"p2","slug":"demo-p2","url":"https://demo-p2.preview.x","expires_at":"2026-01-02T00:00:00Z"}`)})
	}()
	rec = req("POST", base, map[string]any{"release_id": "v2", "ttl_seconds": 3600})
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("demo-p2")) {
		t.Fatalf("preview create: %d %s", rec.Code, rec.Body)
	}

	// Delete requires preview_id.
	if rec := req("DELETE", base, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("preview delete no id: %d", rec.Code)
	}
	go func() {
		task := answerTaskInner(t, store, daemonID)
		want := "/v1/preview?org_id=acme&app_name=demo&preview_id=p2"
		if task.Method != "DELETE" || task.Path != want {
			t.Errorf("bad preview delete task: %s %s (want %s)", task.Method, task.Path, want)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"deleted":true}`)})
	}()
	rec = req("DELETE", base+"?preview_id=p2", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview delete: %d %s", rec.Code, rec.Body)
	}
}

// Alert-channel relays: org-scoped GET/PUT/DELETE; PUT canonicalizes
// org_id to the slug and the secret passes through write-only.
func TestAlertChannelRelays(t *testing.T) {
	store, h, _, token, org, reg := linkedFixture(t)
	store.NoteSeen(reg.Daemon.ID)
	daemonID := reg.Daemon.ID
	req := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		r := httptest.NewRequest(method, path, rdr)
		r.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// PUT: body org_id id-form → slug.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "PUT" || task.Path != "/v1/alert-channels" {
			t.Errorf("bad channel put: %s %s", task.Method, task.Path)
		}
		var m map[string]any
		_ = json.Unmarshal(task.Body, &m)
		if m["org_id"] != "acme" || m["url"] != "https://hooks.example.com/x" || m["secret"] != "s3" {
			t.Errorf("channel body wrong: %s", task.Body)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"org_id":"acme","url":"https://hooks.example.com/x"}`)})
	}()
	rec := req("PUT", "/v1/alert-channels", map[string]any{
		"org_id": org.ID, "url": "https://hooks.example.com/x", "secret": "s3",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("channel put: %d %s", rec.Code, rec.Body)
	}

	// GET: org query carries slug; daemon's secret-free response passes.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "GET" || task.Path != "/v1/alert-channels?org_id=acme" {
			t.Errorf("bad channel get: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"org_id":"acme","url":"https://hooks.example.com/x"}`)})
	}()
	rec = req("GET", "/v1/alert-channels?org_id="+org.ID, nil)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("hooks.example.com")) {
		t.Fatalf("channel get: %d %s", rec.Code, rec.Body)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("s3")) {
		t.Fatal("secret leaked through relay")
	}

	// DELETE.
	go func() {
		task := answerTaskInner(t, store, daemonID)
		if task.Method != "DELETE" || task.Path != "/v1/alert-channels?org_id=acme" {
			t.Errorf("bad channel delete: %s %s", task.Method, task.Path)
		}
		_ = store.Resolve(daemonID, TunnelResult{ID: task.ID, Status: 200,
			Body: []byte(`{"deleted":"acme"}`)})
	}()
	rec = req("DELETE", "/v1/alert-channels?org_id="+org.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("channel delete: %d %s", rec.Code, rec.Body)
	}
}

func TestCreateOrgRejectsNonSlugNames(t *testing.T) {
	_, h, _, token, _, _ := linkedFixture(t)
	for _, name := range []string{"*", "Acme", "my org", "a"} {
		rec := postAuth(t, h, "/v1/orgs", map[string]string{"name": name}, token)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("org name %q should 400, got %d", name, rec.Code)
		}
	}
	rec := postAuth(t, h, "/v1/orgs", map[string]string{"name": "acme-corp"}, token)
	if rec.Code != http.StatusOK {
		t.Fatalf("slug org name should pass, got %d: %s", rec.Code, rec.Body)
	}
}

func TestSubscriptionBlocksFailsClosed(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	for _, st := range []string{"incomplete", "paused", "bogus", "", "canceled", "unpaid", "past_due", "incomplete_expired"} {
		store.UpsertSubscription("org-x", Subscription{OrgID: "org-x", Status: st})
		if !store.SubscriptionBlocks("org-x") {
			t.Fatalf("status %q should block", st)
		}
	}
	for _, st := range []string{"trialing", "active"} {
		store.UpsertSubscription("org-x", Subscription{OrgID: "org-x", Status: st})
		if store.SubscriptionBlocks("org-x") {
			t.Fatalf("status %q should allow", st)
		}
	}
}

func TestPairingCodeIs128Bit(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	acct, _ := store.CreateAccount("pair@x.io")
	org, err := store.CreateOrg(acct.ID, "pair-org", "linked")
	if err != nil {
		t.Fatal(err)
	}
	link, err := store.CreateLink(org.ID)
	if err != nil {
		t.Fatal(err)
	}
	// 16 random bytes → 32 lowercase hex chars. Registration is
	// unauthenticated, so anything shorter is brute-forceable in the TTL.
	if len(link.Code) != 32 {
		t.Fatalf("pairing code is %d chars, want 32 (128-bit)", len(link.Code))
	}
	if _, err := hex.DecodeString(link.Code); err != nil {
		t.Fatalf("pairing code not hex: %v", err)
	}
}

func secondLinkedDaemon(t *testing.T, store *Store, email, orgName string) Registration {
	t.Helper()
	acct, _ := store.CreateAccount(email)
	org, err := store.CreateOrg(acct.ID, orgName, "linked")
	if err != nil {
		t.Fatal(err)
	}
	link, err := store.CreateLink(org.ID)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := store.RegisterDaemon(link.Code, "second")
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func TestRepoBindingsAreMultiClaimant(t *testing.T) {
	store, _, _, _, _, regA := linkedFixture(t)
	regB := secondLinkedDaemon(t, store, "b@x.io", "org-b")

	if err := store.TrackBinding(regA.Daemon.ID, "acme/repo", "add", "p1"); err != nil {
		t.Fatal(err)
	}
	// Claims are additive across orgs — repo names are self-asserted, so
	// squatting cannot steal deliveries: the webhook relay tries every
	// claimant until one accepts the HMAC signature.
	if err := store.TrackBinding(regB.Daemon.ID, "acme/repo", "add", "p1"); err != nil {
		t.Fatal(err)
	}
	cands := store.DaemonCandidatesForRepo("acme/repo")
	if len(cands) != 2 {
		t.Fatalf("expected 2 claimants, got %d", len(cands))
	}
	// A daemon may only withdraw its OWN claim.
	if err := store.TrackBinding(regB.Daemon.ID, "acme/foreign", "remove", "p1"); err == nil {
		t.Fatal("foreign claim remove allowed")
	}
	if err := store.TrackBinding(regA.Daemon.ID, "acme/foreign", "add", "p1"); err != nil {
		t.Fatal(err)
	}
	if err := store.TrackBinding(regB.Daemon.ID, "acme/foreign", "remove", "p1"); err == nil {
		t.Fatal("remove of another daemon's claim allowed")
	}
	// Withdrawing leaves the other claimant routing.
	if err := store.TrackBinding(regB.Daemon.ID, "acme/repo", "remove", "p1"); err != nil {
		t.Fatal(err)
	}
	if d := store.DaemonForRepo("acme/repo"); d == nil || d.ID != regA.Daemon.ID {
		t.Fatal("primary claimant lost after co-claimant withdrew")
	}
	// Snapshots reconcile only the reporting daemon's claims.
	store.ReplaceBindingsFor(regB.Daemon.ID, []RepoClaim{{Repo: "acme/repo", Proof: "p1"}, {Repo: "b/repo", Proof: "p1"}, {Repo: "b/new", Proof: "p1"}})
	cands = store.DaemonCandidatesForRepo("acme/repo")
	if len(cands) != 2 {
		t.Fatalf("snapshot dropped foreign claim: %d claimants", len(cands))
	}
	if d := store.DaemonForRepo("b/new"); d == nil || d.ID != regB.Daemon.ID {
		t.Fatal("own-org binding missing after snapshot")
	}
	// Unknown daemons cannot bind at all.
	if err := store.TrackBinding("daemon_ghost", "x/y", "add"); err == nil {
		t.Fatal("unknown daemon bound a repo")
	}
}

func TestResolveRejectsForeignDaemon(t *testing.T) {
	store, _, _, _, _, regA := linkedFixture(t)
	regB := secondLinkedDaemon(t, store, "b2@x.io", "org-c")

	if _, err := store.Enqueue(regA.Daemon.ID, TunnelTask{ID: "t1", Method: http.MethodGet, Path: "/v1/status"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Resolve(regB.Daemon.ID, TunnelResult{ID: "t1", Status: http.StatusOK}); err == nil {
		t.Fatal("foreign daemon resolved another daemon's task")
	}
	if err := store.Resolve(regA.Daemon.ID, TunnelResult{ID: "t1", Status: http.StatusOK, Body: []byte("ok")}); err != nil {
		t.Fatal(err)
	}
}

func TestCorruptStateFailsClosed(t *testing.T) {
	dir := t.TempDir()
	bad := dir + "/state.json"
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMALLCLOUD_CP_STORE", "json")
	if _, err := NewStoreFromEnv(bad); err == nil {
		t.Fatal("corrupt state file must fail startup, not boot empty")
	}
	if _, err := NewStoreFromEnv(dir + "/absent.json"); err != nil {
		t.Fatalf("absent state file should boot fresh: %v", err)
	}
}

func TestRegisterDaemonRateLimited(t *testing.T) {
	_, h, _, _, _, _ := linkedFixture(t)
	for i := 0; i < 10; i++ {
		rec := post(t, h, "/v1/daemons/register", map[string]string{"code": "deadbeef"})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d, want 401", i, rec.Code)
		}
	}
	rec := post(t, h, "/v1/daemons/register", map[string]string{"code": "deadbeef"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("11th attempt: got %d, want 429", rec.Code)
	}
}

func TestRemoveDaemonRevokesAccess(t *testing.T) {
	store, h, acct, token, org, reg := linkedFixture(t)
	d := reg.Daemon

	// Self-delete with the tunnel credential works and kills the record.
	req := httptest.NewRequest(http.MethodDelete, "/v1/daemons/"+d.ID, nil)
	req.Header.Set("Authorization", "Bearer "+d.ID+":"+reg.Secret)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("self-delete: %d %s", rec.Code, rec.Body)
	}
	if store.DaemonByID(d.ID) != nil {
		t.Fatal("daemon record survived delete")
	}
	if _, err := store.Authenticate(d.ID, reg.Secret); err == nil {
		t.Fatal("deleted daemon credential still authenticates")
	}
	// Account-side delete of an unknown daemon → 404.
	req = httptest.NewRequest(http.MethodDelete, "/v1/daemons/"+d.ID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("account delete missing daemon: %d", rec.Code)
	}
	_ = acct
	_ = org
}

func TestDeleteDaemonAccountScoped(t *testing.T) {
	store, h, _, token, _, reg := linkedFixture(t)
	d := reg.Daemon

	// Foreign account → 403.
	_, otherTok := store.CreateAccount("mallory@x.io")
	req := httptest.NewRequest(http.MethodDelete, "/v1/daemons/"+d.ID, nil)
	req.Header.Set("Authorization", "Bearer "+otherTok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign delete: %d", rec.Code)
	}
	// Owner account → 200.
	req = httptest.NewRequest(http.MethodDelete, "/v1/daemons/"+d.ID, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner delete: %d %s", rec.Code, rec.Body)
	}
	// Daemon cannot delete a *different* daemon — reg2's credential
	// targeting reg3's ID must 403.
	reg2 := secondLinkedDaemon(t, store, "b2@x.io", "org-b")
	reg3 := secondLinkedDaemon(t, store, "b3@x.io", "org-c")
	req = httptest.NewRequest(http.MethodDelete, "/v1/daemons/"+reg3.Daemon.ID, nil)
	req.Header.Set("Authorization", "Bearer "+reg2.Daemon.ID+":"+reg2.Secret)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-daemon delete: %d", rec.Code)
	}
}

func TestRegisterDaemonEvictsPriorBYO(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	acct, _ := store.CreateAccount("dev@x.io")
	org, _ := store.CreateOrg(acct.ID, "acme", "linked")
	link1, _ := store.CreateLink(org.ID)
	reg1, _ := store.RegisterDaemon(link1.Code, "first")
	// Re-link the same org: the newest credential wins, the old one dies.
	link2, _ := store.CreateLink(org.ID)
	reg2, _ := store.RegisterDaemon(link2.Code, "second")
	if store.DaemonByID(reg1.Daemon.ID) != nil {
		t.Fatal("stale BYO daemon credential survived re-register")
	}
	if store.DaemonByID(reg2.Daemon.ID) == nil {
		t.Fatal("new daemon missing after re-register")
	}
	if _, err := store.Authenticate(reg1.Daemon.ID, reg1.Secret); err == nil {
		t.Fatal("evicted daemon secret still authenticates")
	}
}

func TestRelayTimeoutFor(t *testing.T) {
	if got := relayTimeoutFor(http.MethodGet, "/v1/deploy"); got != 60*time.Second {
		t.Fatalf("GET deploy: %v", got)
	}
	if got := relayTimeoutFor(http.MethodPost, "/v1/status?x=1"); got != 60*time.Second {
		t.Fatalf("POST status: %v", got)
	}
	for _, p := range []string{"/v1/deploy", "/v1/preview", "/v1/rollback",
		"/v1/canary", "/v1/restore", "/v1/prune", "/v1/apps",
		"/v1/apps/acme/demo/source", "/v1/apps/acme/demo/env"} {
		if got := relayTimeoutFor(http.MethodPost, p); got != relayLongMs {
			t.Fatalf("%s: got %v, want %v", p, got, relayLongMs)
		}
	}
}

func TestStripeWebhookOrgNameResolvesToID(t *testing.T) {
	store, h, _, _, org, _ := linkedFixture(t)
	s := NewServer(store)
	s.SetStripeSecret("whsec_test")
	h = s.Handler()

	// subscription_data metadata carrying only org_name (no org_id) must
	// still land the subscription under org.ID — otherwise the billing
	// gate never sees it.
	ev := map[string]any{
		"type": "customer.subscription.created",
		"data": map[string]any{"object": map[string]any{
			"id": "sub_123", "customer": "cus_1", "status": "active",
			"metadata": map[string]string{"org_name": org.Name},
		}},
	}
	body, _ := json.Marshal(ev)
	ts := time.Now().Unix()
	mac := hmac.New(sha256.New, []byte("whsec_test"))
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	sig := hex.EncodeToString(mac.Sum(nil))

	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe", bytes.NewReader(body))
	req.Header.Set("Stripe-Signature", fmt.Sprintf("t=%d,v1=%s", ts, sig))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d %s", rec.Code, rec.Body)
	}
	sub := store.SubscriptionFor(org.ID)
	if sub == nil || sub.StripeSubID != "sub_123" {
		t.Fatalf("subscription not keyed by org ID: %+v", sub)
	}
	if store.SubscriptionBlocks(org.ID) {
		t.Fatal("active subscription blocks deploys")
	}
}

func TestRelayHostedGate(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	srv := NewServer(store)
	h := srv.Handler()
	acct, token := store.CreateAccount("dev@x.io")
	org, _ := store.CreateOrg(acct.ID, "hosted-org", "hosted")
	link, _ := store.CreateLink(org.ID)
	reg, _ := store.RegisterDaemon(link.Code, "worker-1")
	store.NoteSeen(reg.Daemon.ID)

	// Generic relay must honor the same §4.2 hosted-compute gate as
	// relayOrgRequest — otherwise it is a back door while isolation is off.
	req := httptest.NewRequest(http.MethodPost,
		"/v1/relay/"+reg.Daemon.ID+"/v1/deploy", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("expected 501 hosted gate, got %d: %s", rec.Code, rec.Body)
	}
}

func TestMeteringRejectsOversizedKeys(t *testing.T) {
	_, h, _, _, _, reg := linkedFixture(t)
	auth := "Bearer " + reg.Daemon.ID + ":" + reg.Secret

	for _, extra := range []map[string]string{
		{"app": strings.Repeat("a", 200), "delta_usd": "0.5", "month": "2026-11"},
		{"app": "demo", "delta_usd": "0.5", "month": strings.Repeat("m", 200)},
		{"app": "bad app!", "delta_usd": "0.5", "month": "2026-11"},
	} {
		body, _ := json.Marshal(map[string]any{"kind": "metering", "extra": extra})
		req := httptest.NewRequest(http.MethodPost, "/v1/tunnel/events", bytes.NewReader(body))
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %+v, got %d", extra, rec.Code)
		}
	}
}

func TestWebhookRelaySkipsFailingClaimant(t *testing.T) {
	store, h, _, _, _, regA := linkedFixture(t)
	// Second claimant must be a different org — BYO orgs evict prior
	// daemon credentials on re-register, so one org can't hold two.
	acct2, _ := store.CreateAccount("other@x.io")
	org2, err := store.CreateOrg(acct2.ID, "other", "linked")
	if err != nil {
		t.Fatalf("org2: %v", err)
	}
	link2, err := store.CreateLink(org2.ID)
	if err != nil {
		t.Fatalf("link2: %v", err)
	}
	regB, err := store.RegisterDaemon(link2.Code, "second")
	if err != nil {
		t.Fatalf("register2: %v", err)
	}
	// Both daemons claim the repo; regA answers 503 (e.g. no webhook
	// secret configured) — the relay must still reach regB's 202.
	if err := store.TrackBinding(regA.Daemon.ID, "acme/app-repo", "add", "p1"); err != nil {
		t.Fatal(err)
	}
	if err := store.TrackBinding(regB.Daemon.ID, "acme/app-repo", "add", "p1"); err != nil {
		t.Fatal(err)
	}
	answer := func(d *LinkedDaemon, status int, body string) {
		for i := 0; i < 400; i++ {
			if task := store.Poll(d.ID, 50*time.Millisecond); task != nil {
				if task.Path != "/webhooks/github" {
					return
				}
				_ = store.Resolve(d.ID, TunnelResult{
					ID: task.ID, Status: status,
					Headers: map[string]string{"Content-Type": "application/json"},
					Body:    []byte(body),
				})
				return
			}
		}
	}
	go answer(&regA.Daemon, 503, `{"error":"no webhook secret"}`)
	go answer(&regB.Daemon, 202, `{"outcome":"deploy"}`)

	payload := `{"repository":{"full_name":"acme/app-repo"},"ref":"refs/heads/main"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/github", bytes.NewReader([]byte(payload)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("relay must reach the accepting claimant: %d %s", rec.Code, rec.Body)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"outcome":"deploy"`)) {
		t.Fatalf("webhook body: %s", rec.Body)
	}
}

func TestRepoClaimsValidatedAndBounded(t *testing.T) {
	store, _, _, _, _, reg := linkedFixture(t)

	// Malformed repo names are rejected outright.
	for _, bad := range []string{
		"", "noslash", "a/b/c", "a b/c", "a/../b", "a//b",
		strings.Repeat("x", maxRepoClaimLen+1) + "/y",
		"owner/" + strings.Repeat("x", maxRepoClaimLen),
	} {
		if err := store.TrackBinding(reg.Daemon.ID, bad, "add"); err == nil {
			t.Fatalf("invalid repo claim accepted: %q", bad)
		}
	}

	// Snapshot path drops invalid repos instead of persisting them.
	store.ReplaceBindingsFor(reg.Daemon.ID, []RepoClaim{{Repo: "ok/repo", Proof: "p1"}, {Repo: "bad repo!", Proof: "p1"}, {Repo: "x", Proof: "p1"}, {Repo: "ok/repo", Proof: "p1"}})
	if d := store.DaemonForRepo("ok/repo"); d == nil || d.ID != reg.Daemon.ID {
		t.Fatal("valid repo missing after snapshot")
	}
	if store.DaemonForRepo("bad repo!") != nil || store.DaemonForRepo("x") != nil {
		t.Fatal("invalid repo persisted via snapshot")
	}

	// Per-daemon claim cap bounds self-asserted state growth.
	for i := 0; i < maxRepoClaimsPerDaemon+10; i++ {
		_ = store.TrackBinding(reg.Daemon.ID, fmt.Sprintf("org%d/repo%d", i, i), "add")
	}
	mine := 0
	for _, claims := range store.repoClaims {
		if _, ok := claims[reg.Daemon.ID]; ok {
			mine++
		}
	}
	if mine != maxRepoClaimsPerDaemon {
		t.Fatalf("expected %d claims capped, got %d", maxRepoClaimsPerDaemon, mine)
	}
}

func TestStripeWebhookUnresolvedOrgRetries(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	srv := NewServer(store)
	srv.SetStripeSecret("whsec_test")
	h := srv.Handler()

	// A subscription lifecycle event for an org Stripe metadata cannot
	// resolve must 500 so Stripe retries — a 202 would silently drop the
	// subscription record and leave billing fail-open.
	for _, typ := range []string{
		"customer.subscription.created",
		"customer.subscription.updated",
		"customer.subscription.deleted",
		"invoice.payment_failed",
	} {
		payload := `{"type":"` + typ + `","data":{"object":{"id":"sub_x","customer":"cus_x","metadata":{}}}}`
		req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe", bytes.NewReader([]byte(payload)))
		req.Header.Set("Stripe-Signature", stripeSig([]byte(payload), "whsec_test", time.Now().Unix()))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s unresolved org: got %d, want 500", typ, rec.Code)
		}
	}

	// Unrelated event types still 202-ack when the org is unresolved.
	payload := `{"type":"customer.created","data":{"object":{"id":"cus_x","metadata":{}}}}`
	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe", bytes.NewReader([]byte(payload)))
	req.Header.Set("Stripe-Signature", stripeSig([]byte(payload), "whsec_test", time.Now().Unix()))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK && rec.Code != http.StatusAccepted {
		t.Fatalf("unrelated event unresolved org: got %d", rec.Code)
	}
}

func TestRepoClaimsVerifiedExclusive(t *testing.T) {
	store, _, _, _, _, regA := linkedFixture(t)
	regB := secondLinkedDaemon(t, store, "squat@x.io", "org-squat")

	// Legit owner claims first, squatter claims the same repo after.
	if err := store.TrackBinding(regA.Daemon.ID, "acme/private", "add", "p1"); err != nil {
		t.Fatal(err)
	}
	if err := store.TrackBinding(regB.Daemon.ID, "acme/private", "add", "p1"); err != nil {
		t.Fatal(err)
	}
	if got := len(store.DaemonCandidatesForRepo("acme/private")); got != 2 {
		t.Fatalf("pre-verification candidates = %d, want 2", got)
	}
	// Owner accepts a delivery (2xx) → verified; squatter never sees
	// another payload for this repo.
	store.MarkRepoVerified("acme/private", regA.Daemon.ID)
	cands := store.DaemonCandidatesForRepo("acme/private")
	if len(cands) != 1 || cands[0].ID != regA.Daemon.ID {
		t.Fatalf("verified routing leaked to unverified claimant: %+v", cands)
	}
	// A later squatter claim is equally excluded.
	regC := secondLinkedDaemon(t, store, "squat2@x.io", "org-squat2")
	if err := store.TrackBinding(regC.Daemon.ID, "acme/private", "add", "p1"); err != nil {
		t.Fatal(err)
	}
	cands = store.DaemonCandidatesForRepo("acme/private")
	if len(cands) != 1 || cands[0].ID != regA.Daemon.ID {
		t.Fatalf("late squatter claim got payloads: %+v", cands)
	}
	// Verified flag dies with the claim — a re-claim restarts
	// unverified, so with no verified claimant every claimant is tried.
	if err := store.TrackBinding(regA.Daemon.ID, "acme/private", "remove", "p1"); err != nil {
		t.Fatal(err)
	}
	store.MarkRepoVerified("acme/private", regB.Daemon.ID)
	if err := store.TrackBinding(regB.Daemon.ID, "acme/private", "remove", "p1"); err != nil {
		t.Fatal(err)
	}
	if err := store.TrackBinding(regB.Daemon.ID, "acme/private", "add", "p1"); err != nil {
		t.Fatal(err)
	}
	// regB (re-claimed) + regC (never verified) → bootstrap: both tried.
	if got := len(store.DaemonCandidatesForRepo("acme/private")); got != 2 {
		t.Fatalf("re-claim kept stale verified flag: %d candidates", got)
	}
	// Unknown daemon / unclaimed repo can't be marked.
	store.MarkRepoVerified("acme/private", "daemon_ghost")
	store.MarkRepoVerified("acme/never-claimed", regA.Daemon.ID)
}

func TestRepoClaimsProofConsistency(t *testing.T) {
	store, _, _, _, _, regA := linkedFixture(t)
	regB := secondLinkedDaemon(t, store, "squat@x.io", "org-squat")

	// A claim without a webhook proof can never verify a delivery's
	// signature — it is never a relay candidate.
	if err := store.TrackBinding(regA.Daemon.ID, "acme/no-proof", "add"); err != nil {
		t.Fatal(err)
	}
	if got := store.DaemonCandidatesForRepo("acme/no-proof"); got != nil {
		t.Fatalf("unproven claim got candidacy: %+v", got)
	}

	// Claimants presenting different proofs are contested — the CP
	// fails closed rather than route payloads to a possible squatter.
	if err := store.TrackBinding(regA.Daemon.ID, "acme/private", "add", "proofA"); err != nil {
		t.Fatal(err)
	}
	if err := store.TrackBinding(regB.Daemon.ID, "acme/private", "add", "proofB"); err != nil {
		t.Fatal(err)
	}
	if got := store.DaemonCandidatesForRepo("acme/private"); got != nil {
		t.Fatalf("contested repo routed payloads: %+v", got)
	}

	// A squatter cannot pin itself verified while contested — and a
	// forged 2xx on a consistent claim set only pins within it.
	store.MarkRepoVerified("acme/private", regB.Daemon.ID)
	if got := store.DaemonCandidatesForRepo("acme/private"); got != nil {
		t.Fatalf("contested repo routed payloads after mark: %+v", got)
	}

	// regB updating to the shared proof converges the set (e.g. the
	// squatter withdraws or corrects its report) — both claims are now
	// consistent, and regB's earlier verified mark makes it exclusive.
	if err := store.TrackBinding(regB.Daemon.ID, "acme/private", "add", "proofA"); err != nil {
		t.Fatal(err)
	}
	cands := store.DaemonCandidatesForRepo("acme/private")
	if len(cands) != 1 || cands[0].ID != regB.Daemon.ID {
		t.Fatalf("verified claimant not exclusive after convergence: %+v", cands)
	}
}

func TestReadTaskBodyRejectsOverflow(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/x", bytes.NewReader(make([]byte, maxTaskBody+1)))
	if body, ok := readTaskBody(rec, req); ok || body != nil {
		t.Fatal("overflow body accepted")
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/v1/x", bytes.NewReader(make([]byte, maxTaskBody)))
	body, ok := readTaskBody(rec, req)
	if !ok || len(body) != maxTaskBody {
		t.Fatalf("boundary body rejected: ok=%v len=%d", ok, len(body))
	}
}

func TestReadReplicaRejectsMutations(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	store.readOnly = true // reader role over an unversioned backend is
	// only reachable via direct construction in tests; env path guards it.
	s := NewServer(store)
	h := s.Handler()

	rec := post(t, h, "/v1/accounts", map[string]string{"email": "dev@x.io"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("mutation on replica: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "CP_READ_ONLY") {
		t.Fatalf("missing code: %s", rec.Body)
	}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"role":"reader"`) {
		t.Fatalf("healthz: %d %s", rec.Code, rec.Body)
	}
}

func TestInvoiceEndpoint(t *testing.T) {
	store, h, acct, token, org, reg := linkedFixture(t)
	auth := "Bearer " + reg.Daemon.ID + ":" + reg.Secret

	send := func(extra map[string]string) {
		body, _ := json.Marshal(map[string]any{"kind": "metering", "extra": extra})
		req := httptest.NewRequest(http.MethodPost, "/v1/tunnel/events", bytes.NewReader(body))
		req.Header.Set("Authorization", auth)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("metering event: %d", rec.Code)
		}
	}
	send(map[string]string{"app": "demo", "total_usd": "1.555", "month": "2026-11"})
	send(map[string]string{"app": "api", "delta_usd": "0.40", "month": "2026-11"})
	send(map[string]string{"app": "demo", "total_usd": "9.99", "month": "2026-10"}) // other month excluded

	store.UpsertSubscription(org.ID, Subscription{Status: "active", Plan: "app_monthly"})

	get := func(path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Unauthenticated → 401.
	if rec := get("/v1/invoice?org_id=acme&month=2026-11", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: expected 401, got %d", rec.Code)
	}
	// Other account's org → 403.
	_, otherTok := store.CreateAccount("other@x.io")
	if rec := get("/v1/invoice?org_id=acme&month=2026-11", otherTok); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign account: expected 403, got %d", rec.Code)
	}
	// Bad month → 400.
	if rec := get("/v1/invoice?org_id=acme&month=2026-13", token); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad month: expected 400, got %d", rec.Code)
	}

	rec := get("/v1/invoice?org_id=acme&month=2026-11", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("invoice: %d %s", rec.Code, rec.Body)
	}
	var inv OrgInvoice
	if err := json.Unmarshal(rec.Body.Bytes(), &inv); err != nil {
		t.Fatalf("decode invoice: %v", err)
	}
	if inv.OrgID != org.ID || inv.OrgName != "acme" || inv.Month != "2026-11" || inv.Currency != "USD" {
		t.Fatalf("invoice header: %+v", inv)
	}
	if inv.Subscription == nil || inv.Subscription.Status != "active" {
		t.Fatalf("subscription missing: %+v", inv.Subscription)
	}
	if len(inv.LineItems) != 2 {
		t.Fatalf("line items: %+v", inv.LineItems)
	}
	// Sorted by app name: api before demo.
	if inv.LineItems[0].AppName != "api" || inv.LineItems[0].AmountUSD != 0.40 {
		t.Fatalf("api line: %+v", inv.LineItems[0])
	}
	if inv.LineItems[1].AppName != "demo" || inv.LineItems[1].AmountUSD != 1.56 {
		t.Fatalf("demo line (1.555 rounds to 1.56): %+v", inv.LineItems[1])
	}
	if inv.TotalUSD != 1.96 {
		t.Fatalf("total: %v", inv.TotalUSD)
	}
	_ = acct

	// Empty month → current UTC month, empty statement.
	rec = get("/v1/invoice?org_id=acme", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("default month: %d", rec.Code)
	}
	var empty OrgInvoice
	if err := json.Unmarshal(rec.Body.Bytes(), &empty); err != nil {
		t.Fatalf("decode empty: %v", err)
	}
	if len(empty.LineItems) != 0 || empty.TotalUSD != 0 {
		t.Fatalf("expected empty statement, got %+v", empty)
	}
}

func TestInvoiceForValidation(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	acct, _ := store.CreateAccount("dev@x.io")
	org, _ := store.CreateOrg(acct.ID, "acme", "linked")
	for _, bad := range []string{"2026-1", "2026-00", "2026-13", "26-11", "2026/11", "nov"} {
		if _, err := store.InvoiceFor(&org, bad); err == nil {
			t.Fatalf("month %q accepted", bad)
		}
	}
	for _, good := range []string{"", "2026-01", "2026-12"} {
		if _, err := store.InvoiceFor(&org, good); err != nil {
			t.Fatalf("month %q rejected: %v", good, err)
		}
	}
}
