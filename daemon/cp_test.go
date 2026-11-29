package daemon

import (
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

func newCPFixture(t *testing.T) (*httptest.Server, *cp.Store, string) {
	t.Helper()
	store := cp.NewStore(t.TempDir() + "/cp-state.json")
	srv := httptest.NewServer(cp.NewServer(store).Handler())
	t.Cleanup(srv.Close)

	acct := store.CreateAccount("dev@x.io")
	org, err := store.CreateOrg(acct.ID, "acme", "linked")
	if err != nil {
		t.Fatalf("org: %v", err)
	}
	link, err := store.CreateLink(org.ID)
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	return srv, store, link.Code
}

func TestCloudRegister(t *testing.T) {
	srv, _, code := newCPFixture(t)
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

	// Bad code → error.
	d2 := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d2.CloudRegister(context.Background(), srv.URL, "bad-code", "x"); err == nil {
		t.Fatal("expected register error for bad code")
	}
}

func TestCloudLinkPersists(t *testing.T) {
	srv, _, code := newCPFixture(t)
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
	srv, store, code := newCPFixture(t)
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
		req.Header.Set("Authorization", "Bearer "+link.DaemonID+":"+link.Secret)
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
