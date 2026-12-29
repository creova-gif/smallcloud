package cp

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/creova-gif/smallcloud/pkg/githubapp"
)

func testAppPEM(t *testing.T) (string, *rsa.PrivateKey) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)})), k
}

// ghFlowFixture builds a server with the GitHub App flow configured
// against a fake GitHub API and returns the pieces tests need.
func ghFlowFixture(t *testing.T, gh http.Handler) (*Store, http.Handler, Account, string, Org, Registration) {
	t.Helper()
	store, _, acct, token, org, reg := linkedFixture(t)
	ghSrv := httptest.NewServer(gh)
	t.Cleanup(ghSrv.Close)
	s := NewServer(store)
	s.SetGitHubAppConfig(GitHubAppConfig{
		APIBase:      ghSrv.URL,
		PublicURL:    "https://cp.example.com",
		ClientID:     "Iv1.testclient",
		ClientSecret: "testsecret",
	})
	return store, s.Handler(), acct, token, org, reg
}

func getAuth(t *testing.T, h http.Handler, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestGitHubAppManifestAndCallback(t *testing.T) {
	pemStr, _ := testAppPEM(t)
	var converted bool
	gh := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app-manifests/one-time-code/conversions" {
			converted = true
			u, p, ok := r.BasicAuth()
			if !ok || u != "Iv1.testclient" || p != "testsecret" {
				t.Errorf("bad basic auth %q/%q", u, p)
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 777, "slug": "smallcloud-acme", "node_id": "A_1",
				"client_id": "Iv1.app", "client_secret": "sec",
				"webhook_secret": "whsec", "pem": pemStr,
				"created_at": time.Now().UTC().Format(time.RFC3339),
			})
			return
		}
		t.Errorf("unexpected github call %s", r.URL.Path)
	})
	store, h, acct, token, org, _ := ghFlowFixture(t, gh)

	// Manifest requires account auth.
	if rec := getAuth(t, h, "/v1/github-app/manifest?org=acme", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth manifest: %d", rec.Code)
	}
	rec := getAuth(t, h, "/v1/github-app/manifest?org=acme", token)
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Manifest map[string]any `json:"manifest"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&out)
	m := out.Manifest
	if m["name"] != "smallcloud-acme" {
		t.Fatalf("name=%v", m["name"])
	}
	hook := m["hook_attributes"].(map[string]any)
	if hook["url"] != "https://cp.example.com/v1/webhooks/github" {
		t.Fatalf("hook url=%v", hook["url"])
	}
	// Least-privilege permission audit (EXP-F tail): comments need
	// issues:write, tarball fetch needs only contents:read, and
	// pull_requests perms must not creep back in unused.
	perms := m["default_permissions"].(map[string]any)
	want := map[string]string{
		"contents": "read", "statuses": "write",
		"issues": "write", "metadata": "read",
	}
	if len(perms) != len(want) {
		t.Fatalf("permissions=%v", perms)
	}
	for k, v := range want {
		if perms[k] != v {
			t.Fatalf("permission %s=%v want %s", k, perms[k], v)
		}
	}
	redirect := m["redirect_url"].(string)
	u, err := url.Parse(redirect)
	if err != nil || !strings.HasPrefix(u.Path, "/v1/github-app/callback/") {
		t.Fatalf("redirect_url=%s", redirect)
	}
	// GitHub rejects manifest redirect_urls carrying a query string —
	// the nonce must live in the path, not ?state=.
	if u.RawQuery != "" {
		t.Fatalf("redirect_url must not carry a query: %s", redirect)
	}
	state := strings.TrimPrefix(u.Path, "/v1/github-app/callback/")
	if state == "" {
		t.Fatal("no state nonce in redirect_url path")
	}
	if m["setup_url"] != "https://cp.example.com/v1/github-app/install/callback" {
		t.Fatalf("setup_url=%v", m["setup_url"])
	}

	// Callback with a bogus state fails closed.
	if rec := getAuth(t, h, "/v1/github-app/callback/bogus?code=x", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("bogus state: %d", rec.Code)
	}
	rec = getAuth(t, h, "/v1/github-app/callback/"+state+"?code=one-time-code", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("callback: %d %s", rec.Code, rec.Body)
	}
	if !converted {
		t.Fatal("manifest code was not exchanged")
	}
	var cb struct {
		AppID      int64  `json:"app_id"`
		Slug       string `json:"slug"`
		InstallURL string `json:"install_url"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&cb)
	if cb.AppID != 777 || cb.Slug != "smallcloud-acme" {
		t.Fatalf("callback: %+v", cb)
	}
	app := store.GitHubAppFor(org.ID)
	if app == nil || app.AppID != 777 || app.PEM == "" || app.WebhookSecret != "whsec" {
		t.Fatalf("stored app: %+v", app)
	}
	// The account that started the flow is bound — a second account's
	// state can't exist, but verify the record is org-scoped.
	if app.OrgID != org.ID {
		t.Fatalf("org=%s", app.OrgID)
	}
	_ = acct
}

func TestGitHubAppInstallAndTokenVending(t *testing.T) {
	pemStr, _ := testAppPEM(t)
	var mintCalls, repoCalls int
	gh := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/app/installations/55":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": 55, "app_id": 777,
				"account":              map[string]string{"login": "acme"},
				"repository_selection": "selected",
				"created_at":           time.Now().UTC().Format(time.RFC3339),
			})
		case r.URL.Path == "/app/installations/55/access_tokens" && r.Method == http.MethodPost:
			mintCalls++
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"token":      "ghs_vended",
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		case r.URL.Path == "/installation/repositories":
			repoCalls++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"repositories": []map[string]string{
					{"full_name": "acme/api"}, {"full_name": "acme/web"},
				},
			})
		default:
			t.Errorf("unexpected github call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	store, h, _, token, org, reg := ghFlowFixture(t, gh)
	err := store.SetGitHubApp(OrgGitHubApp{
		OrgID: org.ID, AppID: 777, Slug: "smallcloud-acme",
		ClientID: "Iv1.app", ClientSecret: "sec", WebhookSecret: "whsec",
		PEM: pemStr,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Install redirect carries an install nonce.
	req := httptest.NewRequest(http.MethodGet, "/v1/github-app/install?org=acme", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("install redirect: %d %s", rec.Code, rec.Body)
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "https://github.com/apps/smallcloud-acme/installations/new?") {
		t.Fatalf("location=%s", loc)
	}
	installState := strings.TrimPrefix(loc, "https://github.com/apps/smallcloud-acme/installations/new?state=")

	// Callback records the installation + seeds repo names.
	rec = getAuth(t, h, "/v1/github-app/install/callback?installation_id=55&state="+installState, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("install callback: %d %s", rec.Code, rec.Body)
	}
	var icb struct {
		InstallationID int64  `json:"installation_id"`
		Account        string `json:"account"`
		Repos          int    `json:"repos"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&icb)
	if icb.InstallationID != 55 || icb.Account != "acme" || icb.Repos != 2 {
		t.Fatalf("install callback: %+v", icb)
	}
	if repoCalls != 1 {
		t.Fatalf("repo list calls=%d", repoCalls)
	}
	instID, ok := store.GitHubInstallationForRepo(org.ID, "acme/api")
	if !ok || instID != 55 {
		t.Fatalf("repo resolve: %d %v", instID, ok)
	}

	// Daemon-authed token vending.
	auth := "Bearer " + reg.Daemon.ID + ":" + reg.Secret
	req = httptest.NewRequest(http.MethodGet, "/v1/daemons/github-token?repo=acme/api", nil)
	req.Header.Set("Authorization", auth)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("github-token: %d %s", rec.Code, rec.Body)
	}
	var tok struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&tok)
	if tok.Token != "ghs_vended" || tok.ExpiresAt == "" {
		t.Fatalf("token: %+v", tok)
	}
	if mintCalls != 1 {
		t.Fatalf("mint calls=%d (cache should dedupe)", mintCalls)
	}

	// Unknown repo → 404; daemon still gets nothing rather than a
	// token scoped to the wrong installation.
	req = httptest.NewRequest(http.MethodGet, "/v1/daemons/github-token?repo=other/repo", nil)
	req.Header.Set("Authorization", auth)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("uncovered repo: %d", rec.Code)
	}
}

func TestGitHubAppTokenVendingOrgWithoutApp(t *testing.T) {
	_, h, _, _, _, reg := linkedFixture(t)
	req := httptest.NewRequest(http.MethodGet, "/v1/daemons/github-token?repo=acme/api", nil)
	req.Header.Set("Authorization", "Bearer "+reg.Daemon.ID+":"+reg.Secret)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("no-app org: %d", rec.Code)
	}
}

func TestGitHubAppWebhookRegistry(t *testing.T) {
	pemStr, _ := testAppPEM(t)
	gh := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected github call %s", r.URL.Path)
	})
	store, h, _, _, org, _ := ghFlowFixture(t, gh)
	err := store.SetGitHubApp(OrgGitHubApp{
		OrgID: org.ID, AppID: 777, Slug: "smallcloud-acme", PEM: pemStr,
	})
	if err != nil {
		t.Fatal(err)
	}

	postWebhook := func(event string, body string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/github", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", event)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	created := `{"action":"created","installation":{"id":55,"app_id":777,"account":{"login":"acme"},"repository_selection":"selected"},"repositories":[{"full_name":"acme/api"}]}`
	if code := postWebhook("installation", created); code != http.StatusAccepted {
		t.Fatalf("installation webhook: %d", code)
	}
	instID, ok := store.GitHubInstallationForRepo(org.ID, "acme/api")
	if !ok || instID != 55 {
		t.Fatal("created event not recorded")
	}

	added := `{"action":"added","installation":{"id":55,"app_id":777,"account":{"login":"acme"},"repository_selection":"selected"},"repositories_added":[{"full_name":"acme/docs"}]}`
	if code := postWebhook("installation_repositories", added); code != http.StatusAccepted {
		t.Fatalf("repos_added webhook: %d", code)
	}
	if _, ok := store.GitHubInstallationForRepo(org.ID, "acme/docs"); !ok {
		t.Fatal("added repo not merged")
	}

	removed := `{"action":"removed","installation":{"id":55,"app_id":777,"account":{"login":"acme"},"repository_selection":"selected"},"repositories_removed":[{"full_name":"acme/api"}]}`
	if code := postWebhook("installation_repositories", removed); code != http.StatusAccepted {
		t.Fatalf("repos_removed webhook: %d", code)
	}
	if _, ok := store.GitHubInstallationForRepo(org.ID, "acme/api"); ok {
		t.Fatal("removed repo still resolves")
	}
	if _, ok := store.GitHubInstallationForRepo(org.ID, "acme/docs"); !ok {
		t.Fatal("unrelated repo lost")
	}

	// An installation event for an unregistered app_id falls through
	// to normal relay routing (unbound_repo 202), not registry_updated.
	foreign := `{"action":"created","installation":{"id":99,"app_id":12345,"account":{"login":"evil"}},"repositories":[{"full_name":"evil/x"}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/github", strings.NewReader(foreign))
	req.Header.Set("X-GitHub-Event", "installation")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("foreign app webhook: %d", rec.Code)
	}
	var outcome struct {
		Outcome string `json:"outcome"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&outcome)
	if outcome.Outcome == "registry_updated" {
		t.Fatal("foreign app_id must not touch the registry")
	}
}

func TestGitHubAppRegistryPersists(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir + "/state.json")
	acct, _ := store.CreateAccount("dev@x.io")
	org, _ := store.CreateOrg(acct.ID, "acme", "linked")
	pemStr, _ := testAppPEM(t)
	if err := store.SetGitHubApp(OrgGitHubApp{
		OrgID: org.ID, AppID: 777, Slug: "smallcloud-acme", PEM: pemStr,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertGitHubInstallation(org.ID, githubapp.Installation{
		ID: 55, AppID: 777, AccountLogin: "acme", RepositorySelection: "selected",
	}, []string{"acme/api"}, false); err != nil {
		t.Fatal(err)
	}
	store.Close()

	store2 := NewStore(dir + "/state.json")
	app := store2.GitHubAppFor(org.ID)
	if app == nil || app.AppID != 777 {
		t.Fatalf("app not persisted: %+v", app)
	}
	instID, ok := store2.GitHubInstallationForRepo(org.ID, "acme/api")
	if !ok || instID != 55 {
		t.Fatal("installation not persisted")
	}
}
