package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/creova-gif/smallcloud/cp"
)

func newCPFixture(t *testing.T) (*httptest.Server, *cp.Store, string, string) {
	t.Helper()
	store := cp.NewStore(t.TempDir() + "/cp-state.json")
	cpSrv := cp.NewServer(store)
	cpSrv.SetManagedStorage(&cp.ManagedStorage{
		Bucket: "sc-managed", AccessKey: "AKIATEST", SecretKey: "s3cr3t",
	})
	// Fixture orgs are "linked"; tests exercise the managed-bucket pull,
	// which the CP gates behind the shared-creds opt-in for linked daemons.
	cpSrv.SetSharedBucketCreds(true)
	srv := httptest.NewServer(cpSrv.Handler())
	t.Cleanup(srv.Close)

	acct, acctToken := store.CreateAccount("dev@x.io")
	org, err := store.CreateOrg(acct.ID, "acme", "linked")
	if err != nil {
		t.Fatalf("org: %v", err)
	}
	link, err := store.CreateLink(org.ID)
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	return srv, store, link.Code, acctToken
}

func TestCloudRegister(t *testing.T) {
	srv, _, code, _ := newCPFixture(t)
	d := NewDaemon(t.TempDir(), t.TempDir())

	link, err := d.CloudRegister(context.Background(), srv.URL, code, "home-box")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if link.DaemonID == "" || link.Secret == "" || link.CPURL != srv.URL {
		t.Fatalf("bad link: %+v", link)
	}
	if got := d.CloudLinkState(); got == nil || got.DaemonID != link.DaemonID {
		t.Fatalf("state: %+v", got)
	}
	// The CP-minted relay token is installed as an ordinary scoped token.
	var relay *TokenRecord
	for _, tok := range d.ListTokens() {
		if tok.Label == "cp-relay" {
			t := tok
			relay = &t
		}
	}
	if relay == nil || relay.OrgScope != "acme" {
		t.Fatalf("relay token not installed: %+v", d.ListTokens())
	}

	// Bad code → error.
	d2 := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d2.CloudRegister(context.Background(), srv.URL, "bad-code", "x"); err == nil {
		t.Fatal("expected register error for bad code")
	}
}

func TestCloudLinkPersists(t *testing.T) {
	srv, _, code, _ := newCPFixture(t)
	dir, appDir := t.TempDir(), t.TempDir()
	d := NewDaemon(dir, appDir)
	if _, err := d.CloudRegister(context.Background(), srv.URL, code, "home"); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := d.SaveState(dir + "/state.json"); err != nil {
		t.Fatalf("save: %v", err)
	}

	d2 := NewDaemon(dir, appDir)
	if err := d2.LoadState(dir + "/state.json"); err != nil {
		t.Fatalf("load: %v", err)
	}
	link := d2.CloudLinkState()
	if link == nil || link.Secret == "" {
		t.Fatalf("link not restored: %+v", link)
	}

	d2.CloudUnlink()
	if d2.CloudLinkState() != nil {
		t.Fatal("unlink did not clear")
	}
}

func TestTunnelExecutesAgainstDaemon(t *testing.T) {
	srv, store, code, acctToken := newCPFixture(t)
	d := NewDaemon(t.TempDir(), t.TempDir())
	link, err := d.CloudRegister(context.Background(), srv.URL, code, "home")
	if err != nil {
		t.Fatalf("register: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go d.StartTunnel(ctx)
	t.Cleanup(d.StopTunnel)

	// Wait for the tunnel goroutine to be running, then relay a request
	// through CP — it should be executed by the daemon's real handler.
	deadline := time.Now().Add(10 * time.Second)
	for !d.tunnelRunning.Load() {
		if time.Now().After(deadline) {
			t.Fatal("tunnel never started")
		}
		time.Sleep(10 * time.Millisecond)
	}

	var resp *http.Response
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest(http.MethodGet,
			fmt.Sprintf("%s/v1/relay/%s/v1/apps", srv.URL, link.DaemonID), nil)
		// /v1/relay is account-authed — the tunnel credential must be rejected.
		req.Header.Set("Authorization", "Bearer "+acctToken)
		resp, err = http.DefaultClient.Do(req)
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("relay status %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "{") {
		t.Fatalf("relay body: %s", body)
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("relay body not json: %v", err)
	}

	// Linked daemon authenticates against CP.
	if _, err := store.Authenticate(link.DaemonID, link.Secret); err != nil {
		t.Fatalf("daemon auth: %v", err)
	}
}

func TestBindingEventsReachCP(t *testing.T) {
	srv, store, code, _ := newCPFixture(t)
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.CloudRegister(context.Background(), srv.URL, code, "home"); err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := d.AddBinding("acme/repo", "acme", "demo", "main"); err != nil {
		t.Fatalf("bind: %v", err)
	}

	// Event is fire-and-forget — poll the repo index briefly.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if got := store.DaemonForRepo("acme/repo"); got != nil && got.ID == d.CloudLinkState().DaemonID {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := store.DaemonForRepo("acme/repo"); got == nil || got.ID != d.CloudLinkState().DaemonID {
		t.Fatal("binding event never reached CP repo index")
	}

	if err := d.RemoveBinding("acme/repo"); err != nil {
		t.Fatalf("unbind: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if store.DaemonForRepo("acme/repo") == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if store.DaemonForRepo("acme/repo") != nil {
		t.Fatal("remove event never cleared repo index")
	}
}

func TestManagedBucketPull(t *testing.T) {
	srv, _, code, _ := newCPFixture(t)
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.CloudRegister(context.Background(), srv.URL, code, "home"); err != nil {
		t.Fatalf("register: %v", err)
	}
	if got := d.managedReplicaURL("acme", "demo"); got != "" {
		t.Fatalf("replica url before pull: %q", got)
	}
	d.fetchManagedBucket()
	if got := d.managedReplicaURL("acme", "demo"); got != "s3://sc-managed/acme/demo" {
		t.Fatalf("managed replica url: %q", got)
	}
	access, secret := d.managedReplicaCreds()
	if access == "" || secret == "" {
		t.Fatal("no managed creds")
	}
}

func TestMeteringEventSent(t *testing.T) {
	srv, store, code, _ := newCPFixture(t)
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.CloudRegister(context.Background(), srv.URL, code, "home"); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := d.budget.RegisterApp("acme", "demo", 10.0, 80.0); err != nil {
		t.Fatalf("register app: %v", err)
	}
	if _, err := d.RecordSpend("acme", "demo", 0.5); err != nil {
		t.Fatalf("record spend: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var got []cp.MeteredSpend
	for time.Now().Before(deadline) {
		var orgID string
		if dm := store.DaemonByID(d.CloudLinkState().DaemonID); dm != nil {
			orgID = dm.OrgID
		}
		got = store.MeteringFor(orgID)
		if len(got) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(got) == 0 || got[0].DeltaUSD != 0.5 {
		t.Fatalf("metering not received: %+v", got)
	}
}

func TestMeteringReportsOnBreakerTrip(t *testing.T) {
	srv, store, code, _ := newCPFixture(t)
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.CloudRegister(context.Background(), srv.URL, code, "home"); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := d.budget.RegisterApp("acme", "demo", 1.0, 80.0); err != nil {
		t.Fatalf("register app: %v", err)
	}
	// The cap-crossing spend returns the breaker error but the ledger
	// mutation must still reach CP — capping must not hide the bill.
	if _, err := d.RecordSpend("acme", "demo", 1.5); err == nil {
		t.Fatal("expected budget breaker")
	}
	deadline := time.Now().Add(3 * time.Second)
	var got []cp.MeteredSpend
	for time.Now().Before(deadline) {
		var orgID string
		if dm := store.DaemonByID(d.CloudLinkState().DaemonID); dm != nil {
			orgID = dm.OrgID
		}
		got = store.MeteringFor(orgID)
		if len(got) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(got) == 0 || got[0].DeltaUSD != 1.5 {
		t.Fatalf("breaker spend not reported: %+v", got)
	}
}

func TestCloudLinkViaAPIStartsTunnel(t *testing.T) {
	srv, _, code, _ := newCPFixture(t)
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetServeContext(context.Background())
	handler := d.HandlerWithAuth("admintok")

	body, _ := json.Marshal(map[string]string{
		"cp_url": srv.URL, "code": code, "label": "api-link",
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/cloud/link", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer admintok")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("link: %d %s", rec.Code, rec.Body)
	}
	if d.CloudLinkState() == nil {
		t.Fatal("link state not installed")
	}
	// The API path starts the tunnel — the pre-API CLI path needed a
	// daemon restart for the link to take effect.
	deadline := time.Now().Add(3 * time.Second)
	for !d.tunnelRunning.Load() {
		if time.Now().After(deadline) {
			t.Fatal("tunnel never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	d.StopTunnel()

	// Unlink via API stops state. Linking installs the CP relay token, so
	// the request needs the admin credential — the auth floor is real.
	req = httptest.NewRequest(http.MethodDelete, "/v1/cloud/link", nil)
	req.Header.Set("Authorization", "Bearer admintok")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unlink: %d", rec.Code)
	}
	if d.CloudLinkState() != nil {
		t.Fatal("link not cleared")
	}
}

func TestInstallScopedTokenRejectsWildcardScope(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	rec := TokenRecord{ID: "tok_bad", OrgScope: "*", AppScope: "",
		Label: "cp-relay", CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	d.installScopedToken(rec)
	for _, tok := range d.ListTokens() {
		if tok.ID == "tok_bad" && !tok.Revoked {
			t.Fatal("wildcard-scope relay token installed")
		}
	}
	// Empty scope rejected too.
	rec2 := TokenRecord{ID: "tok_empty", OrgScope: "", Label: "cp-relay",
		CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	d.installScopedToken(rec2)
	for _, tok := range d.ListTokens() {
		if tok.ID == "tok_empty" && !tok.Revoked {
			t.Fatal("empty-scope relay token installed")
		}
	}
	// A normal org scope still installs.
	rec3 := TokenRecord{ID: "tok_ok", OrgScope: "acme", Label: "cp-relay",
		CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	d.installScopedToken(rec3)
	found := false
	for _, tok := range d.ListTokens() {
		if tok.ID == "tok_ok" && !tok.Revoked {
			found = true
		}
	}
	if !found {
		t.Fatal("org-scoped relay token not installed")
	}
}

func TestCloudRegisterRejectsPlaintextRemote(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	for _, u := range []string{
		"http://cp.example.com",
		"ftp://cp.example.com",
		"not a url",
	} {
		if _, err := d.CloudRegister(context.Background(), u, "code", "x"); err == nil {
			t.Fatalf("cp_url %q accepted", u)
		}
	}
	// Loopback http stays allowed (local dev CP).
	if _, err := d.CloudRegister(context.Background(), "http://127.0.0.1:1", "code", "x"); err == nil {
		t.Fatal("expected register attempt to reach (and fail at) the CP, not scheme validation")
	} else if strings.Contains(err.Error(), "https outside loopback") {
		t.Fatalf("loopback http wrongly rejected: %v", err)
	}
}
