package cp

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// exportFixture wires account+org+daemon and returns the pieces a test
// needs, including the daemon's tunnel secret for simulated uploads.
// The daemon is marked seen so OnlineDaemonForOrg resolves it.
func exportFixture(t *testing.T) (*Store, *Server, http.Handler, *Account, *Org, *LinkedDaemon, string, string) {
	t.Helper()
	store := NewStore(t.TempDir() + "/state.json")
	s := NewServer(store)
	s.SetExportDir(t.TempDir())
	h := s.Handler()

	acct, acctToken := store.CreateAccount("dev@x.io")
	org, _ := store.CreateOrg(acct.ID, "acme", "linked")
	link, _ := store.CreateLink(org.ID)
	reg, _ := store.RegisterDaemon(link.Code, "home")
	d := reg.Daemon
	store.NoteSeen(d.ID)
	return store, s, h, &acct, &org, &d, reg.Secret, acctToken
}

// fakeExportDaemon polls the store like a real daemon would: on the
// export task it "uploads" bundleBytes to the CP upload endpoint with
// the token from the task header, then resolves the task as 200.
func fakeExportDaemon(t *testing.T, store *Store, h http.Handler, d *LinkedDaemon, secret string, bundle []byte) {
	t.Helper()
	auth := "Bearer " + d.ID + ":" + secret
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			task := store.Poll(d.ID, 50*time.Millisecond)
			if task == nil {
				continue
			}
			token := task.Headers[exportUploadHeader]
			if token == "" {
				_ = store.Resolve(d.ID, TunnelResult{ID: task.ID, Status: 500,
					Body: []byte(`{"error":"no upload token"}`)})
				return
			}
			upReq := httptest.NewRequest(http.MethodPost, "/v1/tunnel/export-upload",
				bytes.NewReader(bundle))
			upReq.Header.Set("Authorization", auth)
			upReq.Header.Set(exportTokenHeader, token)
			upReq.Header.Set("Content-Type", "application/gzip")
			upRec := httptest.NewRecorder()
			h.ServeHTTP(upRec, upReq)
			if upRec.Code != http.StatusOK {
				t.Errorf("upload rejected: %d %s", upRec.Code, upRec.Body.String())
				_ = store.Resolve(d.ID, TunnelResult{ID: task.ID, Status: 502,
					Body: []byte(`{"error":"upload failed"}`)})
				return
			}
			_ = store.Resolve(d.ID, TunnelResult{ID: task.ID, Status: 200,
				Headers: map[string]string{"Content-Type": "application/json"},
				Body:    []byte(`{"uploaded":true}`)})
			return
		}
		t.Error("fake daemon never saw the export task")
	}()
}

func TestCPExportEndToEnd(t *testing.T) {
	store, s, h, _, org, d, secret, acctToken := exportFixture(t)
	bundle := []byte("\x1f\x8b-fake-export-bundle-payload")
	fakeExportDaemon(t, store, h, d, secret, bundle)

	req := httptest.NewRequest(http.MethodGet, "/v1/export?org_id="+org.Name, nil)
	req.Header.Set("Authorization", "Bearer "+acctToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/gzip" {
		t.Fatalf("content-type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "acme-export.tar.gz") {
		t.Fatalf("content-disposition = %q", cd)
	}
	got, _ := io.ReadAll(rec.Body)
	if !bytes.Equal(got, bundle) {
		t.Fatalf("body mismatch: got %d bytes", len(got))
	}

	// The staged bundle is deleted after serving — no customer data
	// left on the CP host.
	entries, err := os.ReadDir(s.exportDir)
	if err != nil {
		t.Fatalf("read export dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("export dir not cleaned: %v", entries)
	}
}

func TestCPExportUploadAuthAndSingleUse(t *testing.T) {
	_, s, h, _, org, d, secret, _ := exportFixture(t)

	// Mint a token the way handleExport does.
	tokenID := s.mintExportToken(d.ID, org)
	auth := "Bearer " + d.ID + ":" + secret

	doUpload := func(authHeader, token string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/tunnel/export-upload", bytes.NewReader(body))
		req.Header.Set("Authorization", authHeader)
		req.Header.Set(exportTokenHeader, token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Wrong daemon credential → 401.
	if rec := doUpload("Bearer "+d.ID+":wrong", tokenID, []byte("x")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad daemon secret: %d", rec.Code)
	}
	// Unknown token → 403.
	if rec := doUpload(auth, "exp_nonexistent", []byte("x")); rec.Code != http.StatusForbidden {
		t.Fatalf("unknown token: %d", rec.Code)
	}
	// Happy path.
	if rec := doUpload(auth, tokenID, []byte("bundle")); rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	// Single-use: replay → 403.
	if rec := doUpload(auth, tokenID, []byte("bundle2")); rec.Code != http.StatusForbidden {
		t.Fatalf("token replay: %d", rec.Code)
	}
	// A different daemon holding the same token → 403.
	token2 := s.mintExportToken("daemon_other", org)
	if rec := doUpload(auth, token2, []byte("x")); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-daemon token: %d", rec.Code)
	}
}

func TestCPExportRequiresAccountAndOwnedOrg(t *testing.T) {
	store, _, h, _, org, _, _, acctToken := exportFixture(t)

	// No auth → 401.
	req := httptest.NewRequest(http.MethodGet, "/v1/export?org_id="+org.Name, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no auth: %d", rec.Code)
	}
	// Foreign account → 403.
	_, otherToken := store.CreateAccount("other@x.io")
	req = httptest.NewRequest(http.MethodGet, "/v1/export?org_id="+org.Name, nil)
	req.Header.Set("Authorization", "Bearer "+otherToken)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign org: %d", rec.Code)
	}
	// Unknown org → 403.
	req = httptest.NewRequest(http.MethodGet, "/v1/export?org_id=nosuchorg", nil)
	req.Header.Set("Authorization", "Bearer "+acctToken)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unknown org: %d", rec.Code)
	}
}
