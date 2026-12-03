package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func gateDaemon(t *testing.T, visibility string) (*Daemon, string) {
	t.Helper()
	dir := t.TempDir()
	d := NewDaemon(dir+"/cg", dir+"/rep")
	d.metaMu.Lock()
	d.appMeta["acme/demo"] = AppMeta{OrgID: "acme", AppName: "demo",
		Domain: "demo.acme.example", Visibility: visibility}
	d.metaMu.Unlock()
	return d, "acme/demo"
}

func TestGatePublicAppNoToken(t *testing.T) {
	d, _ := gateDaemon(t, "")
	req := httptest.NewRequest("GET", "/v1/gate/acme/demo", nil)
	req.SetPathValue("org", "acme")
	req.SetPathValue("app", "demo")
	rec := httptest.NewRecorder()
	d.handleGate(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("public app gated: %d", rec.Code)
	}
}

func TestGatePrivateRequiresToken(t *testing.T) {
	d, _ := gateDaemon(t, "private")
	req := httptest.NewRequest("GET", "/v1/gate/acme/demo", nil)
	req.SetPathValue("org", "acme")
	req.SetPathValue("app", "demo")
	rec := httptest.NewRecorder()
	d.handleGate(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("private app without token: %d, want 401", rec.Code)
	}
}

func mintShareFor(t *testing.T, d *Daemon) string {
	t.Helper()
	req := httptest.NewRequest("POST", "/v1/apps/acme/demo/shares", nil)
	req.SetPathValue("org", "acme")
	req.SetPathValue("app", "demo")
	rec := httptest.NewRecorder()
	d.handleMintShare(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("mint share: %d", rec.Code)
	}
	var res struct{ Token string }
	json.NewDecoder(rec.Body).Decode(&res)
	return res.Token
}

func TestGateShareTokenGrants(t *testing.T) {
	d, _ := gateDaemon(t, "private")
	token := mintShareFor(t, d)
	if !strings.HasPrefix(token, "sc_share_") {
		t.Fatalf("bad token prefix: %q", token)
	}
	// Cookie path.
	req := httptest.NewRequest("GET", "/v1/gate/acme/demo", nil)
	req.SetPathValue("org", "acme")
	req.SetPathValue("app", "demo")
	req.AddCookie(&http.Cookie{Name: "sc_key", Value: token})
	rec := httptest.NewRecorder()
	d.handleGate(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("valid cookie token rejected: %d", rec.Code)
	}
	// ?key= link path → 302 + cookie.
	req = httptest.NewRequest("GET", "/v1/gate/acme/demo?key="+token, nil)
	req.SetPathValue("org", "acme")
	req.SetPathValue("app", "demo")
	rec = httptest.NewRecorder()
	d.handleGate(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("valid ?key= expected 302, got %d", rec.Code)
	}
	if ck := rec.Header().Get("Set-Cookie"); !strings.Contains(ck, "sc_key=") {
		t.Fatal("expected sc_key cookie on link redemption")
	}
}

func TestRevokedShareDenied(t *testing.T) {
	d, _ := gateDaemon(t, "private")
	token := mintShareFor(t, d)
	body, _ := json.Marshal(map[string]string{"token": token})
	req := httptest.NewRequest("DELETE", "/v1/apps/acme/demo/shares", bytes.NewReader(body))
	req.SetPathValue("org", "acme")
	req.SetPathValue("app", "demo")
	rec := httptest.NewRecorder()
	d.handleRevokeShare(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d", rec.Code)
	}
	g := httptest.NewRequest("GET", "/v1/gate/acme/demo", nil)
	g.SetPathValue("org", "acme")
	g.SetPathValue("app", "demo")
	g.AddCookie(&http.Cookie{Name: "sc_key", Value: token})
	grec := httptest.NewRecorder()
	d.handleGate(grec, g)
	if grec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token accepted: %d", grec.Code)
	}
}

func TestSetVisibilityPersistsAndReapplies(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(dir+"/cg", dir+"/rep")
	d.SetStateDir(dir, 0)
	d.metaMu.Lock()
	d.appMeta["acme/demo"] = AppMeta{OrgID: "acme", AppName: "demo", Domain: "d.e"}
	d.metaMu.Unlock()
	body, _ := json.Marshal(map[string]string{"visibility": "private"})
	req := httptest.NewRequest("PUT", "/v1/apps/acme/demo/visibility", bytes.NewReader(body))
	req.SetPathValue("org", "acme")
	req.SetPathValue("app", "demo")
	rec := httptest.NewRecorder()
	d.handleSetVisibility(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("set visibility: %d", rec.Code)
	}
	d2 := NewDaemon(dir+"/cg2", dir+"/rep2")
	if err := d2.LoadState(dir + "/state.json"); err != nil {
		t.Fatal(err)
	}
	if d2.appMeta["acme/demo"].Visibility != "private" {
		t.Fatal("visibility not persisted")
	}
}

func TestPrivateRouteEmitsForwardAuth(t *testing.T) {
	entry := RouteEntry{OrgID: "acme", AppName: "demo", Domain: "d.e",
		ActiveUpstream: "127.0.0.1:9000", Private: true}
	out := renderCaddyfile(entry, "", "", "127.0.0.1:8080")
	if !strings.Contains(out, "forward_auth 127.0.0.1:8080") {
		t.Fatalf("no forward_auth in private route:\n%s", out)
	}
	if !strings.Contains(out, "uri /v1/gate/acme/demo") {
		t.Fatalf("gate URI missing:\n%s", out)
	}
	if !strings.Contains(out, "log_skip @sharekey") {
		t.Fatalf("share-key log_skip missing from private route:\n%s", out)
	}
	public := RouteEntry{OrgID: "acme", AppName: "demo", Domain: "d.e",
		ActiveUpstream: "127.0.0.1:9000"}
	if strings.Contains(renderCaddyfile(public, "", "", "127.0.0.1:8080"), "forward_auth") {
		t.Fatal("public route got forward_auth")
	}
	if strings.Contains(renderCaddyfile(public, "", "", "127.0.0.1:8080"), "log_skip") {
		t.Fatal("public route got share-key log_skip")
	}
}

func TestAppEnvKeysNamesOnly(t *testing.T) {
	d, _ := gateDaemon(t, "")
	d.metaMu.Lock()
	m := d.appMeta["acme/demo"]
	m.Env = map[string]string{"DATABASE_URL": "s3cr3t-value", "API_KEY": "topsecret"}
	d.appMeta["acme/demo"] = m
	d.metaMu.Unlock()

	req := httptest.NewRequest("GET", "/v1/apps/acme/demo/env", nil)
	req.SetPathValue("org", "acme")
	req.SetPathValue("app", "demo")
	rec := httptest.NewRecorder()
	d.handleAppEnv(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("env keys: %d", rec.Code)
	}
	var res struct {
		EnvKeys []string `json:"env_keys"`
	}
	json.NewDecoder(rec.Body).Decode(&res)
	if len(res.EnvKeys) != 2 || res.EnvKeys[0] != "API_KEY" || res.EnvKeys[1] != "DATABASE_URL" {
		t.Fatalf("env keys: %v", res.EnvKeys)
	}
	if strings.Contains(rec.Body.String(), "s3cr3t") || strings.Contains(rec.Body.String(), "topsecret") {
		t.Fatal("env values leaked in names-only response")
	}
}

func TestAppEnvKeysUnknownApp(t *testing.T) {
	d, _ := gateDaemon(t, "")
	req := httptest.NewRequest("GET", "/v1/apps/acme/ghost/env", nil)
	req.SetPathValue("org", "acme")
	req.SetPathValue("app", "ghost")
	rec := httptest.NewRecorder()
	d.handleAppEnv(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown app: %d", rec.Code)
	}
}

func TestTokenOrgScopeFilterAndRevoke(t *testing.T) {
	d := NewDaemon(t.TempDir()+"/cg", t.TempDir()+"/rep")
	recA, _, err := d.MintToken("ci", "acme", "")
	if err != nil {
		t.Fatal(err)
	}
	recB, _, err := d.MintToken("ci", "beta", "")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = d.MintToken("root", "", "")
	if err != nil {
		t.Fatal(err)
	}

	// org_scope filter returns only that org's tokens — never "*" admin.
	req := httptest.NewRequest("GET", "/v1/tokens?org_scope=acme", nil)
	rec := httptest.NewRecorder()
	d.handleListTokens(rec, req)
	var list struct {
		Tokens []TokenRecord `json:"tokens"`
	}
	json.NewDecoder(rec.Body).Decode(&list)
	if len(list.Tokens) != 1 || list.Tokens[0].ID != recA.ID {
		t.Fatalf("scope filter: %+v", list.Tokens)
	}

	// Revoking another org's token with a scope claim → 404.
	req = httptest.NewRequest("DELETE", "/v1/tokens?id="+recB.ID+"&org_scope=acme", nil)
	rec = httptest.NewRecorder()
	d.handleDeleteToken(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-org revoke: %d", rec.Code)
	}

	// Owning org can revoke.
	req = httptest.NewRequest("DELETE", "/v1/tokens?id="+recB.ID+"&org_scope=beta", nil)
	rec = httptest.NewRecorder()
	d.handleDeleteToken(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("own-org revoke: %d %s", rec.Code, rec.Body)
	}
}

func TestShareMintCap(t *testing.T) {
	d, _ := gateDaemon(t, "private")
	for i := 0; i < maxShareTokens; i++ {
		mintShareFor(t, d)
	}
	req := httptest.NewRequest("POST", "/v1/apps/acme/demo/shares", nil)
	req.SetPathValue("org", "acme")
	req.SetPathValue("app", "demo")
	rec := httptest.NewRecorder()
	d.handleMintShare(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("mint past cap: %d, want 429", rec.Code)
	}
}

func TestPrivateRouteFailsClosedWithoutGateAddr(t *testing.T) {
	entry := RouteEntry{OrgID: "acme", AppName: "demo", Domain: "d.e",
		ActiveUpstream: "127.0.0.1:9000", Private: true}
	out := renderCaddyfile(entry, "", "", "")
	if strings.Contains(out, "reverse_proxy") || strings.Contains(out, "forward_auth") {
		t.Fatalf("private app without gate addr must not proxy:\n%s", out)
	}
	if !strings.Contains(out, "503") {
		t.Fatalf("expected fail-closed 503:\n%s", out)
	}
}
