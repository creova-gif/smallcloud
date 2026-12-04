package daemon

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testAppKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestMintAppJWTVerifies(t *testing.T) {
	key := testAppKey(t)
	creds := &appCredentials{appID: 42, key: key}
	jwt, err := creds.mintAppJWT(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt has %d parts", len(parts))
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("jwt signature invalid: %v", err)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	if claims["iss"].(float64) != 42 {
		t.Fatalf("iss=%v", claims["iss"])
	}
}

func TestAppCredentialsFromEnv(t *testing.T) {
	t.Setenv("SMALLCLOUD_GITHUB_APP_ID", "")
	if c := appCredentialsFromEnv(); c != nil {
		t.Fatal("expected nil without app id")
	}
	key := testAppKey(t)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	t.Setenv("SMALLCLOUD_GITHUB_APP_ID", "99")
	t.Setenv("SMALLCLOUD_GITHUB_APP_PRIVATE_KEY", string(pemBytes))
	c := appCredentialsFromEnv()
	if c == nil || c.appID != 99 {
		t.Fatalf("creds=%+v", c)
	}
	if _, err := c.mintAppJWT(time.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestAppMinterTokenForCaches(t *testing.T) {
	key := testAppKey(t)
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("missing bearer")
		}
		if r.URL.Path != "/app/installations/7/access_tokens" {
			t.Errorf("path=%s", r.URL.Path)
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"token":      "ghs_inst",
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	}))
	defer srv.Close()

	m := newGitHubAppMinter(&appCredentials{appID: 1, key: key})
	m.apiBase = srv.URL
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		tok, err := m.tokenFor(ctx, 7)
		if err != nil || tok != "ghs_inst" {
			t.Fatalf("tok=%q err=%v", tok, err)
		}
	}
	if calls != 1 {
		t.Fatalf("expected 1 mint call, got %d", calls)
	}
}

func TestGitTokenSourceFallback(t *testing.T) {
	key := testAppKey(t)
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"token":      "ghs_app",
			"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	}))
	defer srv.Close()
	m := newGitHubAppMinter(&appCredentials{appID: 1, key: key})
	m.apiBase = srv.URL

	ts := &gitTokenSource{
		pat:    "ghp_pat",
		minter: m,
		resolve: func(repo string) (int64, bool) {
			if repo == "acme/app" {
				return 9, true
			}
			return 0, false
		},
	}
	if got := ts.TokenFor(context.Background(), "acme/app"); got != "ghs_app" {
		t.Fatalf("app token=%q", got)
	}
	if got := ts.TokenFor(context.Background(), "other/repo"); got != "ghp_pat" {
		t.Fatalf("pat fallback=%q", got)
	}
	if calls != 1 {
		t.Fatalf("mints=%d", calls)
	}
	// Mint failure degrades to PAT, not an error.
	m2 := newGitHubAppMinter(&appCredentials{appID: 1, key: key})
	m2.apiBase = "http://127.0.0.1:1"
	ts.minter = m2
	if got := ts.TokenFor(context.Background(), "acme/app"); got != "ghp_pat" {
		t.Fatalf("degraded=%q", got)
	}
}

func TestInstallationForRepo(t *testing.T) {
	d := &Daemon{installations: map[string]AppInstallation{
		"1": {ID: 1, AccountLogin: "acme", RepositorySelection: "selected", RepoFullNames: []string{"acme/api", "acme/web"}},
		"2": {ID: 2, AccountLogin: "bigcorp", RepositorySelection: "all"},
		"3": {ID: 3, AccountLogin: "dead", RepositorySelection: "selected", RepoFullNames: []string{"dead/x"}, Suspended: true},
	}}
	for repo, want := range map[string]int64{
		"acme/api": 1, "ACME/WEB": 1, "bigcorp/anything": 2, "other/repo": 0,
	} {
		if got, ok := d.installationForRepo(repo); ok != (want != 0) || got != want {
			t.Fatalf("repo=%s got=%d,%v want=%d", repo, got, ok, want)
		}
	}
	if _, ok := d.installationForRepo("dead/x"); ok {
		t.Fatal("suspended install must not resolve")
	}
}

func TestParseAndMergeInstallationEvents(t *testing.T) {
	created := []byte(`{"action":"created","installation":{"id":5,"account":{"login":"acme"},"repository_selection":"selected"},"repositories":[{"full_name":"acme/api"},{"full_name":"acme/web"}]}`)
	inst, repos, action, ok := parseGitHubInstallationEvent("installation", created)
	if !ok || action != "created" || inst.ID != 5 || len(repos) != 2 {
		t.Fatalf("inst=%+v repos=%v action=%s ok=%v", inst, repos, action, ok)
	}

	d := &Daemon{}
	d.upsertInstallation(inst, repos, false)

	added := []byte(`{"action":"added","installation":{"id":5,"account":{"login":"acme"},"repository_selection":"selected"},"repositories_added":[{"full_name":"acme/docs"}]}`)
	inst2, delta, action2, ok := parseGitHubInstallationEvent("installation_repositories", added)
	if !ok || action2 != "repos_added" {
		t.Fatalf("action=%s ok=%v", action2, ok)
	}
	d.mergeInstallationRepos(inst2, delta, true)

	removed := []byte(`{"action":"removed","installation":{"id":5,"account":{"login":"acme"},"repository_selection":"selected"},"repositories_removed":[{"full_name":"acme/web"}]}`)
	inst3, delta3, action3, ok := parseGitHubInstallationEvent("installation_repositories", removed)
	if !ok || action3 != "repos_removed" {
		t.Fatalf("action=%s ok=%v", action3, ok)
	}
	d.mergeInstallationRepos(inst3, delta3, false)

	got, ok := d.installationForRepo("acme/docs")
	if !ok || got != 5 {
		t.Fatal("added repo should resolve")
	}
	if _, ok := d.installationForRepo("acme/web"); ok {
		t.Fatal("removed repo must not resolve")
	}

	deleted := []byte(`{"action":"deleted","installation":{"id":5,"account":{"login":"acme"}}}`)
	inst4, _, action4, ok := parseGitHubInstallationEvent("installation", deleted)
	if !ok || action4 != "deleted" {
		t.Fatalf("action=%s ok=%v", action4, ok)
	}
	d.upsertInstallation(inst4, nil, true)
	if _, ok := d.installationForRepo("acme/api"); ok {
		t.Fatal("deleted install must not resolve")
	}
}
