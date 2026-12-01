package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopedTokenOrgIsolation(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	h := d.HandlerWithAuth("admin-token")

	rec, secret, err := d.MintToken("ci", "org-alpha", "")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if !strings.HasPrefix(secret, "sc_") {
		t.Fatalf("unexpected secret format %q", secret)
	}

	call := func(method, path, secret string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Scoped token mutating a different org → 403.
	if got := call("POST", "/v1/rollback", secret, map[string]string{"org_id": "org-beta", "app_name": "x"}).Code; got != http.StatusForbidden {
		t.Fatalf("cross-org mutate: expected 403, got %d", got)
	}
	// Same-org read → not 403.
	if got := call("GET", "/v1/status?org_id=org-alpha&app_name=micro-crm", secret, nil).Code; got == http.StatusForbidden {
		t.Fatal("same-org request denied")
	}
	// Org-less admin surface → 403 for scoped token.
	if got := call("POST", "/v1/rollover", secret, map[string]any{"month": "2027-01", "force": true}).Code; got != http.StatusForbidden {
		t.Fatalf("org-less admin route: expected 403, got %d", got)
	}
	// Token management stays inside the caller's scope: minting is allowed
	// but org_scope is forced to the token's org — "*" cannot be reached.
	resp := call("PUT", "/v1/tokens", secret, map[string]string{"label": "x", "org_scope": "*"})
	if resp.Code != http.StatusOK {
		t.Fatalf("scoped mint: expected 200, got %d", resp.Code)
	}
	var minted struct {
		Record struct {
			OrgScope string `json:"org_scope"`
		} `json:"record"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &minted); err != nil {
		t.Fatalf("decode mint response: %v", err)
	}
	if minted.Record.OrgScope != "org-alpha" {
		t.Fatalf("scoped mint escaped org: got org_scope %q", minted.Record.OrgScope)
	}
	// Listing returns only the caller's org records — never "*" or others.
	resp = call("GET", "/v1/tokens", secret, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("scoped list: expected 200, got %d", resp.Code)
	}
	var listed struct {
		Tokens []struct {
			OrgScope string `json:"org_scope"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	for _, tok := range listed.Tokens {
		if tok.OrgScope != "org-alpha" {
			t.Fatalf("scoped list leaked org_scope %q", tok.OrgScope)
		}
	}
	// Admin env token → all pass (gets 4xx from empty state, never 401/403).
	if got := call("PUT", "/v1/tokens", "admin-token", map[string]string{"label": "x"}).Code; got == http.StatusUnauthorized || got == http.StatusForbidden {
		t.Fatalf("admin denied: %d", got)
	}
	// Bad secret → 401.
	if got := call("GET", "/v1/status?org_id=org-alpha&app_name=x", "sc_wrong", nil).Code; got != http.StatusUnauthorized {
		t.Fatalf("bad secret: expected 401, got %d", got)
	}
	_ = rec
}

func TestScopedTokenAppsFiltered(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	h := d.HandlerWithAuth("admin-token")

	_, secretA, _ := d.MintToken("a", "org-alpha", "")
	_, secretB, _ := d.MintToken("b", "org-beta", "")

	get := func(secret string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/v1/apps", nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, sec := range []string{secretA, secretB} {
		if got := get(sec).Code; got != http.StatusOK {
			t.Fatalf("/v1/apps with scoped token: %d", got)
		}
	}
}

func TestAppScopedTokenSiblingAppDenied(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	h := d.HandlerWithAuth("admin-token")

	_, secret, err := d.MintToken("deployer", "org-alpha", "micro-crm")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	call := func(path string) int {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := call("/v1/status?org_id=org-alpha&app_name=other-app"); got != http.StatusForbidden {
		t.Fatalf("sibling app: expected 403, got %d", got)
	}
	if got := call("/v1/status?org_id=org-alpha&app_name=micro-crm"); got == http.StatusForbidden {
		t.Fatal("scoped app denied its own status")
	}
}

func TestMintedTokenSecretsNotPersisted(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(dir, 1<<20)
	_, secret, err := d.MintToken("ci", "org-alpha", "")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	stateBytes, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("state.json: %v", err)
	}
	if strings.Contains(string(stateBytes), secret) {
		t.Fatal("plaintext secret persisted in state.json")
	}
	if !strings.Contains(string(stateBytes), "secret_sha256") {
		t.Fatal("expected hashed secret in state.json")
	}
}

func TestTokenRestoreAndRevoke(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(dir, 1<<20)
	rec, secret, err := d.MintToken("ci", "org-alpha", "")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	// New daemon on the same state dir sees the token.
	d2 := NewDaemon(t.TempDir(), t.TempDir())
	d2.SetStateDir(dir, 1<<20)
	if err := d2.LoadState(filepath.Join(dir, "state.json")); err != nil {
		t.Fatalf("load: %v", err)
	}
	scope, err := d2.LookupToken(secret)
	if err != nil || scope == nil || scope.OrgID != "org-alpha" {
		t.Fatalf("restored lookup failed: scope=%+v err=%v", scope, err)
	}
	if err := d2.RevokeToken(rec.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := d2.LookupToken(secret); err == nil {
		t.Fatal("revoked token still resolves")
	}
}

func TestLocalModeNoAuth(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	h := d.HandlerWithAuth("") // no env token, no minted tokens → local mode
	req := httptest.NewRequest("GET", "/v1/apps", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("local mode should pass, got %d", rec.Code)
	}
}

func TestPresentedCredential(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer sc_abc")
	if got := presentedCredential(req); got != "sc_abc" {
		t.Fatalf("bearer: %q", got)
	}
	req2 := httptest.NewRequest("GET", "/", nil)
	req2.SetBasicAuth("user", "sc_basic")
	if got := presentedCredential(req2); got != "sc_basic" {
		t.Fatalf("basic: %q", got)
	}
}

func TestScopedTokenPathRouteAuthorize(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	h := d.HandlerWithAuth("admin-token")

	_, orgSecret, err := d.MintToken("relay", "org-alpha", "")
	if err != nil {
		t.Fatalf("mint org: %v", err)
	}
	_, appSecret, err := d.MintToken("app", "org-alpha", "micro-crm")
	if err != nil {
		t.Fatalf("mint app: %v", err)
	}

	call := func(secret, path string) *httptest.ResponseRecorder {
		// Path-scoped route with a non-JSON body — the regression shape:
		// authorize() runs outside mux dispatch so PathValue is empty and
		// extraction must fall back to the positional path parse.
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader("tar-bytes"))
		req.Header.Set("Content-Type", "application/x-tar")
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Org-scoped token reaches the handler (any non-403 outcome — the app
	// needn't exist; we assert the scope check passed).
	if rec := call(orgSecret, "/v1/apps/org-alpha/micro-crm/source"); rec.Code == http.StatusForbidden {
		t.Fatalf("org token wrongly denied on path route: %d %s", rec.Code, rec.Body)
	}
	// Foreign org → 403.
	if rec := call(orgSecret, "/v1/apps/org-beta/micro-crm/source"); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-org should 403: %d", rec.Code)
	}
	// App-scoped token: own app OK, sibling denied.
	if rec := call(appSecret, "/v1/apps/org-alpha/micro-crm/source"); rec.Code == http.StatusForbidden {
		t.Fatalf("app token wrongly denied: %d", rec.Code)
	}
	if rec := call(appSecret, "/v1/apps/org-alpha/other-app/source"); rec.Code != http.StatusForbidden {
		t.Fatalf("sibling app should 403: %d", rec.Code)
	}
}

func TestScopedTokenDeployTargetedByConfigApp(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	h := d.HandlerWithAuth("admin-token")

	_, orgSecret, err := d.MintToken("relay", "org-alpha", "")
	if err != nil {
		t.Fatalf("mint org: %v", err)
	}

	deploy := func(secret, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/deploy", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+secret)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// deployRequest ignores top-level org_id/app_name — the deploy target
	// is config.app.*. A scoped token must be authorized against that,
	// not the attacker-padded top-level fields.
	crossTenant := `{"org_id":"org-alpha","app_name":"x","config":{"app":{"org_id":"org-beta","name":"victim-app"}}}`
	if rec := deploy(orgSecret, crossTenant); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-tenant deploy should 403, got %d: %s", rec.Code, rec.Body)
	}

	// Same-org deploy passes authorization (fails later on validation —
	// any non-403 proves the scope check saw config.app).
	ownTenant := `{"org_id":"org-beta","app_name":"y","config":{"app":{"org_id":"org-alpha","name":"demo"}}}`
	if rec := deploy(orgSecret, ownTenant); rec.Code == http.StatusForbidden {
		t.Fatalf("own-org deploy wrongly denied: %d %s", rec.Code, rec.Body)
	}
}
