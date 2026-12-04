package daemon

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GitHub App credentials (EXP-F P1, docs/designs/expfg-github-app.md).
// The App identity replaces the single-operator PAT for gitops fetches
// and commit statuses: customers install the App on selected repos and
// GitHub issues short-lived installation tokens scoped to exactly
// those repos. SMALLCLOUD_GIT_TOKEN remains the BYO escape hatch.

// AppInstallation records one GitHub App install observed via the
// installation / installation_repositories webhook events (or manual
// registration). It is the repo→installation map the token source
// resolves against.
type AppInstallation struct {
	ID                  int64    `json:"id"`
	AccountLogin        string   `json:"account_login"`
	RepositorySelection string   `json:"repository_selection"` // all|selected
	RepoFullNames       []string `json:"repo_full_names,omitempty"`
	Suspended           bool     `json:"suspended,omitempty"`
	CreatedAt           string   `json:"created_at"`
}

// appCredentials is the operator-owned App identity: app id + RSA
// private key (PEM). Used only to mint JWTs for the installation-token
// endpoint — never sent to GitHub as a bearer itself.
type appCredentials struct {
	appID int64
	key   *rsa.PrivateKey
}

// appCredentialsFromEnv resolves SMALLCLOUD_GITHUB_APP_ID and
// SMALLCLOUD_GITHUB_APP_PRIVATE_KEY (inline PEM) or
// SMALLCLOUD_GITHUB_APP_PRIVATE_KEY_FILE (path). Missing/invalid → nil.
func appCredentialsFromEnv() *appCredentials {
	idStr := strings.TrimSpace(os.Getenv("SMALLCLOUD_GITHUB_APP_ID"))
	if idStr == "" {
		return nil
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		return nil
	}
	pemStr := os.Getenv("SMALLCLOUD_GITHUB_APP_PRIVATE_KEY")
	if strings.TrimSpace(pemStr) == "" {
		if f := strings.TrimSpace(os.Getenv("SMALLCLOUD_GITHUB_APP_PRIVATE_KEY_FILE")); f != "" {
			raw, err := os.ReadFile(f)
			if err != nil {
				return nil
			}
			pemStr = string(raw)
		}
	}
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		if k, err2 := x509.ParsePKCS8PrivateKey(block.Bytes); err2 == nil {
			if rsaKey, ok := k.(*rsa.PrivateKey); ok {
				key = rsaKey
			} else {
				return nil
			}
		} else {
			return nil
		}
	}
	return &appCredentials{appID: id, key: key}
}

// mintAppJWT signs the 10-minute app JWT GitHub requires for
// /app/installations/* calls: iss=app_id, iat=now, exp=now+9min.
func (c *appCredentials) mintAppJWT(now time.Time) (string, error) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"iat": now.Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": c.appID,
	})
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(claims)
	signingInput := header + "." + payload
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// githubAppMinter mints and caches installation access tokens.
// apiBase is injectable for tests (default https://api.github.com).
type githubAppMinter struct {
	creds   *appCredentials
	client  *http.Client
	apiBase string

	mu    sync.Mutex
	cache map[int64]appToken
}

type appToken struct {
	token     string
	expiresAt time.Time
}

func newGitHubAppMinter(creds *appCredentials) *githubAppMinter {
	if creds == nil {
		return nil
	}
	return &githubAppMinter{
		creds:   creds,
		client:  &http.Client{Timeout: 15 * time.Second},
		apiBase: "https://api.github.com",
		cache:   make(map[int64]appToken),
	}
}

// tokenFor returns a cached-or-fresh installation token. Reuse window
// is exp-60s — GitHub tokens live 1h.
func (m *githubAppMinter) tokenFor(ctx context.Context, installationID int64) (string, error) {
	m.mu.Lock()
	if t, ok := m.cache[installationID]; ok && time.Now().Before(t.expiresAt.Add(-60*time.Second)) {
		m.mu.Unlock()
		return t.token, nil
	}
	m.mu.Unlock()

	jwt, err := m.creds.mintAppJWT(time.Now())
	if err != nil {
		return "", err
	}
	url := strings.TrimSuffix(m.apiBase, "/") + "/app/installations/" + strconv.FormatInt(installationID, 10) + "/access_tokens"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte(`{}`)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := m.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("mint installation token: status %d", resp.StatusCode)
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" {
		return "", errors.New("mint installation token: malformed response")
	}
	exp, _ := time.Parse(time.RFC3339, out.ExpiresAt)
	if exp.IsZero() {
		exp = time.Now().Add(time.Hour)
	}
	m.mu.Lock()
	m.cache[installationID] = appToken{token: out.Token, expiresAt: exp}
	m.mu.Unlock()
	return out.Token, nil
}

// TokenSource resolves the best credential for a repo — App
// installation token when the repo has a known installation, else the
// PAT fallback, else "" (public repos). Best-effort: mint failures
// degrade to the PAT rather than failing the fetch.
type TokenSource interface {
	TokenFor(ctx context.Context, repo string) string
}

// gitTokenSource is the daemon's composite credential resolver.
type gitTokenSource struct {
	pat     string
	minter  *githubAppMinter
	resolve func(repo string) (int64, bool) // repo → installation id
}

func (s *gitTokenSource) TokenFor(ctx context.Context, repo string) string {
	if s.minter != nil && s.resolve != nil {
		if id, ok := s.resolve(repo); ok && id > 0 {
			if tok, err := s.minter.tokenFor(ctx, id); err == nil && tok != "" {
				return tok
			}
		}
	}
	return s.pat
}

// --- installation registry -------------------------------------------

// installationForRepo resolves a repo full_name (any case) to its App
// installation id. "all"-selection installs match on account login —
// they cover every repo in that account. Suspended installs don't
// resolve (their tokens are dead anyway).
func (d *Daemon) installationForRepo(repo string) (int64, bool) {
	repo = strings.ToLower(strings.TrimSpace(repo))
	owner := strings.SplitN(repo, "/", 2)[0]
	d.instMu.Lock()
	defer d.instMu.Unlock()
	for _, inst := range d.installations {
		if inst.Suspended {
			continue
		}
		if inst.RepositorySelection == "all" {
			if strings.EqualFold(inst.AccountLogin, owner) {
				return inst.ID, true
			}
			continue
		}
		for _, rn := range inst.RepoFullNames {
			if strings.EqualFold(rn, repo) {
				return inst.ID, true
			}
		}
	}
	return 0, false
}

// upsertInstallation records or updates an installation from a webhook
// event. repos==nil keeps the existing repo list; non-nil replaces it.
func (d *Daemon) upsertInstallation(inst AppInstallation, repos []string, deleted bool) {
	d.instMu.Lock()
	if d.installations == nil {
		d.installations = make(map[string]AppInstallation)
	}
	key := strconv.FormatInt(inst.ID, 10)
	if deleted {
		delete(d.installations, key)
	} else {
		if repos != nil {
			inst.RepoFullNames = repos
		} else if old, ok := d.installations[key]; ok {
			inst.RepoFullNames = old.RepoFullNames
		}
		inst.CreatedAt = time.Now().UTC().Format(time.RFC3339)
		d.installations[key] = inst
	}
	d.instMu.Unlock()
	d.persistNow()
}

// mergeInstallationRepos applies an installation_repositories delta:
// added names union in, removed names drop out. Other installation
// fields refresh from the event payload.
func (d *Daemon) mergeInstallationRepos(inst AppInstallation, delta []string, add bool) {
	d.instMu.Lock()
	if d.installations == nil {
		d.installations = make(map[string]AppInstallation)
	}
	key := strconv.FormatInt(inst.ID, 10)
	cur := d.installations[key]
	inst.RepoFullNames = cur.RepoFullNames
	seen := make(map[string]bool, len(inst.RepoFullNames)+len(delta))
	out := inst.RepoFullNames[:0]
	for _, rn := range inst.RepoFullNames {
		l := strings.ToLower(rn)
		seen[l] = true
		out = append(out, rn)
	}
	for _, rn := range delta {
		l := strings.ToLower(rn)
		if add {
			if !seen[l] {
				seen[l] = true
				out = append(out, rn)
			}
		} else {
			delete(seen, l)
		}
	}
	if !add {
		filtered := out[:0]
		for _, rn := range out {
			if seen[strings.ToLower(rn)] {
				filtered = append(filtered, rn)
			}
		}
		out = filtered
	}
	inst.RepoFullNames = out
	inst.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	d.installations[key] = inst
	d.instMu.Unlock()
	d.persistNow()
}

// parseGitHubInstallationEvent extracts the registry mutation from an
// installation / installation_repositories webhook body. Returns
// handled=false for unrelated actions so the caller can 202-ignore.
func parseGitHubInstallationEvent(eventType string, body []byte) (AppInstallation, []string, string, bool) {
	var raw struct {
		Action       string `json:"action"`
		Installation struct {
			ID     int64 `json:"id"`
			AppID  int64 `json:"app_id"`
			Target struct {
				Login string `json:"login"`
				Type  string `json:"type"`
			} `json:"account"`
			RepositorySelection string  `json:"repository_selection"`
			SuspendedAt         *string `json:"suspended_at"`
		} `json:"installation"`
		Repositories []struct {
			FullName string `json:"full_name"`
		} `json:"repositories"`
		RepositoriesAdded []struct {
			FullName string `json:"full_name"`
		} `json:"repositories_added"`
		RepositoriesRemoved []struct {
			FullName string `json:"full_name"`
		} `json:"repositories_removed"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || raw.Installation.ID == 0 {
		return AppInstallation{}, nil, "", false
	}
	inst := AppInstallation{
		ID:                  raw.Installation.ID,
		AccountLogin:        raw.Installation.Target.Login,
		RepositorySelection: raw.Installation.RepositorySelection,
		Suspended:           raw.Installation.SuspendedAt != nil,
	}
	if inst.RepositorySelection == "" {
		inst.RepositorySelection = "selected"
	}
	switch eventType {
	case "installation":
		switch raw.Action {
		case "created", "new_permissions_accepted":
			repos := make([]string, 0, len(raw.Repositories))
			for _, r := range raw.Repositories {
				repos = append(repos, r.FullName)
			}
			return inst, repos, "created", true
		case "deleted":
			return inst, nil, "deleted", true
		case "suspend":
			inst.Suspended = true
			return inst, nil, "suspended", true
		case "unsuspend":
			inst.Suspended = false
			return inst, nil, "unsuspended", true
		}
	case "installation_repositories":
		switch raw.Action {
		case "added":
			// Merge: fetch current list is not available from the event
			// alone — upsert appends via a sentinel handled by caller.
			return inst, repoNames(raw.RepositoriesAdded), "repos_added", true
		case "removed":
			return inst, repoNames(raw.RepositoriesRemoved), "repos_removed", true
		}
	}
	return AppInstallation{}, nil, "", false
}

func repoNames(rs []struct {
	FullName string `json:"full_name"`
}) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.FullName)
	}
	return out
}

// --- daemon wiring ----------------------------------------------------

// appMinter lazily builds the installation-token minter from env.
func (d *Daemon) appMinter() *githubAppMinter {
	d.appMu.Lock()
	defer d.appMu.Unlock()
	if d.appMinterInit {
		return d.appMinterCache
	}
	d.appMinterInit = true
	d.appMinterCache = newGitHubAppMinter(appCredentialsFromEnv())
	return d.appMinterCache
}

// tokenSource is the composite resolver used by the fetcher and the
// status poster: App installation token → PAT → "".
func (d *Daemon) tokenSource() TokenSource {
	return &gitTokenSource{
		pat:     strings.TrimSpace(os.Getenv("SMALLCLOUD_GIT_TOKEN")),
		minter:  d.appMinter(),
		resolve: d.installationForRepo,
	}
}
