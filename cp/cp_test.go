package cp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func post(t *testing.T, h http.Handler, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAccountOrgLinkRegister(t *testing.T) {
	s := NewServer(NewStore(t.TempDir() + "/state.json"))
	h := s.Handler()

	rec := post(t, h, "/v1/accounts", map[string]string{"email": "dev@x.io"})
	if rec.Code != http.StatusOK {
		t.Fatalf("account: %d %s", rec.Code, rec.Body)
	}
	var acct Account
	_ = json.NewDecoder(rec.Body).Decode(&acct)

	rec = post(t, h, "/v1/orgs", map[string]string{"account_id": acct.ID, "name": "acme", "compute": "linked"})
	if rec.Code != http.StatusOK {
		t.Fatalf("org: %d %s", rec.Code, rec.Body)
	}
	var org Org
	_ = json.NewDecoder(rec.Body).Decode(&org)

	rec = post(t, h, "/v1/links", map[string]string{"org_id": org.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("link: %d %s", rec.Code, rec.Body)
	}
	var link Link
	_ = json.NewDecoder(rec.Body).Decode(&link)

	rec = post(t, h, "/v1/daemons/register", map[string]string{"code": link.Code, "label": "home-box"})
	if rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Daemon LinkedDaemon `json:"daemon"`
		Secret string       `json:"secret"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&out)
	if out.Daemon.ID == "" || out.Secret == "" || out.Daemon.OrgID != org.ID {
		t.Fatalf("bad register: %+v", out)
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

	acct := store.CreateAccount("dev@x.io")
	org, _ := store.CreateOrg(acct.ID, "acme", "linked")
	link, _ := store.CreateLink(org.ID)
	d, secret, _ := store.RegisterDaemon(link.Code, "home")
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

	acct := store.CreateAccount("dev@x.io")
	org, _ := store.CreateOrg(acct.ID, "acme", "linked")
	link, _ := store.CreateLink(org.ID)
	d, secret, _ := store.RegisterDaemon(link.Code, "home")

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
	req.Header.Set("Authorization", "Bearer "+d.ID+":"+secret)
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
	s := NewServer(NewStore(t.TempDir() + "/state.json"))
	h := s.Handler()
	req := httptest.NewRequest(http.MethodGet, "/v1/relay/daemon_nope/v1/apps", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}
