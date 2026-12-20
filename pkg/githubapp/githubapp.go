// Package githubapp is the shared GitHub App credential client used by
// both the edge daemon (BYO installs, EXP-F P1) and the hosted control
// plane (manifest flow + token vending, EXP-F P2 —
// docs/designs/expfg-github-app.md). It owns the RS256 app-JWT mint,
// installation-token exchange + cache, webhook installation-event
// parsing, and the manifest-code conversion call. It never stores
// credentials itself — callers own persistence.
package githubapp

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
	"sync/atomic"
	"time"
)

// Installation records one GitHub App install — the repo→installation
// map token vending resolves against. Persisted by daemon state.json
// (BYO) and cp_state (hosted).
type Installation struct {
	ID                  int64    `json:"id"`
	AppID               int64    `json:"app_id,omitempty"`
	AccountLogin        string   `json:"account_login"`
	RepositorySelection string   `json:"repository_selection"` // all|selected
	RepoFullNames       []string `json:"repo_full_names,omitempty"`
	Suspended           bool     `json:"suspended,omitempty"`
	CreatedAt           string   `json:"created_at"`
}

// Credentials is the App identity: app id + RSA private key (PEM).
// Used only to mint JWTs for /app/installations/* calls — never sent
// to GitHub as a bearer itself.
type Credentials struct {
	AppID int64
	Key   *rsa.PrivateKey
}

// CredentialsFromPEM parses an App id + PEM private key (PKCS1 or
// PKCS8). Returns nil on any invalid input — callers treat that as
// "GitHub App not configured".
func CredentialsFromPEM(appID int64, pemStr string) *Credentials {
	if appID <= 0 {
		return nil
	}
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		k, err2 := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err2 != nil {
			return nil
		}
		rsaKey, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil
		}
		key = rsaKey
	}
	return &Credentials{AppID: appID, Key: key}
}

// CredentialsFromEnv resolves SMALLCLOUD_GITHUB_APP_ID and
// SMALLCLOUD_GITHUB_APP_PRIVATE_KEY (inline PEM) or
// SMALLCLOUD_GITHUB_APP_PRIVATE_KEY_FILE (path). Missing/invalid → nil.
func CredentialsFromEnv() *Credentials {
	idStr := strings.TrimSpace(os.Getenv("SMALLCLOUD_GITHUB_APP_ID"))
	if idStr == "" {
		return nil
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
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
	return CredentialsFromPEM(id, pemStr)
}

// MintJWT signs the 10-minute app JWT GitHub requires for
// /app/installations/* calls: iss=app_id, iat=now, exp=now+9min.
func (c *Credentials) MintJWT(now time.Time) (string, error) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"iat": now.Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": c.AppID,
	})
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(claims)
	signingInput := header + "." + payload
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.Key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// Token is a cached installation access token.
type Token struct {
	Value     string
	ExpiresAt time.Time
}

// Minter mints and caches installation access tokens. APIBase is
// injectable for tests (default https://api.github.com).
type Minter struct {
	creds   *Credentials
	client  *http.Client
	APIBase string
	mu      sync.Mutex
	cache   map[int64]Token
	mints   atomic.Int64 // successful token mints (cache misses)
	hits    atomic.Int64 // cache hits
}

// Stats reports cumulative mint/cache-hit counts for metrics.
func (m *Minter) Stats() (mints, hits int64) {
	return m.mints.Load(), m.hits.Load()
}

func NewMinter(creds *Credentials, apiBase string, client *http.Client) *Minter {
	if creds == nil {
		return nil
	}
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &Minter{
		creds:   creds,
		client:  client,
		APIBase: apiBase,
		cache:   make(map[int64]Token),
	}
}

// TokenFor returns a cached-or-fresh installation token. Reuse window
// is exp-60s — GitHub tokens live 1h.
func (m *Minter) TokenFor(ctx context.Context, installationID int64) (string, time.Time, error) {
	m.mu.Lock()
	if t, ok := m.cache[installationID]; ok && time.Now().Before(t.ExpiresAt.Add(-60*time.Second)) {
		m.mu.Unlock()
		m.hits.Add(1)
		return t.Value, t.ExpiresAt, nil
	}
	m.mu.Unlock()

	jwt, err := m.creds.MintJWT(time.Now())
	if err != nil {
		return "", time.Time{}, err
	}
	url := strings.TrimSuffix(m.APIBase, "/") + "/app/installations/" + strconv.FormatInt(installationID, 10) + "/access_tokens"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte(`{}`)))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := m.client.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, err
	}
	if resp.StatusCode != http.StatusCreated {
		return "", time.Time{}, fmt.Errorf("mint installation token: status %d", resp.StatusCode)
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Token == "" {
		return "", time.Time{}, errors.New("mint installation token: malformed response")
	}
	exp, _ := time.Parse(time.RFC3339, out.ExpiresAt)
	if exp.IsZero() {
		exp = time.Now().Add(time.Hour)
	}
	m.mu.Lock()
	m.cache[installationID] = Token{Value: out.Token, ExpiresAt: exp}
	m.mu.Unlock()
	m.mints.Add(1)
	return out.Token, exp, nil
}

// InstallationToken is the vendored form used by CP token endpoints —
// TokenFor's triple flattened for JSON responses.
type InstallationToken struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// MintInstallationToken mints (or reuses the cached) installation token
// and returns it with its expiry for vendoring to hosted daemons.
func (m *Minter) MintInstallationToken(ctx context.Context, installationID int64) (*InstallationToken, error) {
	tok, exp, err := m.TokenFor(ctx, installationID)
	if err != nil {
		return nil, err
	}
	return &InstallationToken{Token: tok, ExpiresAt: exp}, nil
}

// --- webhook installation events --------------------------------------

// ParseInstallationEvent extracts the registry mutation from an
// installation / installation_repositories webhook body. Returns
// handled=false for unrelated actions so the caller can ignore.
// action is one of created|deleted|suspended|unsuspended|repos_added|
// repos_removed|new_permissions_accepted.
func ParseInstallationEvent(eventType string, body []byte) (Installation, []string, string, bool) {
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
		return Installation{}, nil, "", false
	}
	inst := Installation{
		ID:                  raw.Installation.ID,
		AppID:               raw.Installation.AppID,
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
			return inst, repoNames(raw.RepositoriesAdded), "repos_added", true
		case "removed":
			return inst, repoNames(raw.RepositoriesRemoved), "repos_removed", true
		}
	}
	return Installation{}, nil, "", false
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

// --- manifest flow (CP, EXP-F P2) --------------------------------------

// ManifestResult is what POST /app-manifests/{code}/conversions returns
// after a customer creates the App through the manifest flow.
type ManifestResult struct {
	AppID         int64  `json:"id"`
	Slug          string `json:"slug"`
	NodeID        string `json:"node_id"`
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret"`
	WebhookSecret string `json:"webhook_secret"`
	PEM           string `json:"pem"`
	CreatedAt     string `json:"created_at"`
}

// ExchangeManifestCode converts the one-time `code` GitHub appends to
// the manifest redirect_url into the App's credentials. clientID and
// clientSecret are the CP's own GitHub OAuth app credentials (the
// manifest conversion endpoint authenticates with them via HTTP Basic).
func ExchangeManifestCode(ctx context.Context, client *http.Client, apiBase, clientID, clientSecret, code string) (*ManifestResult, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	url := strings.TrimSuffix(apiBase, "/") + "/app-manifests/" + code + "/conversions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(nil))
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(clientID, clientSecret)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("manifest code exchange: status %d", resp.StatusCode)
	}
	var out ManifestResult
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("manifest code exchange: malformed response: %w", err)
	}
	if out.AppID == 0 || out.PEM == "" || out.Slug == "" {
		return nil, errors.New("manifest code exchange: incomplete app credentials")
	}
	return &out, nil
}

// DescribeInstallation fetches one installation's metadata with the app
// JWT (GET /app/installations/{id}) — used by the CP install callback to
// learn account login, repo selection, and suspended state.
func (m *Minter) DescribeInstallation(ctx context.Context, installationID int64) (*Installation, error) {
	jwt, err := m.creds.MintJWT(time.Now())
	if err != nil {
		return nil, err
	}
	url := strings.TrimSuffix(m.APIBase, "/") + "/app/installations/" + strconv.FormatInt(installationID, 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("describe installation: status %d", resp.StatusCode)
	}
	var raw struct {
		ID     int64 `json:"id"`
		AppID  int64 `json:"app_id"`
		Target struct {
			Login string `json:"login"`
		} `json:"account"`
		RepositorySelection string  `json:"repository_selection"`
		SuspendedAt         *string `json:"suspended_at"`
		CreatedAt           string  `json:"created_at"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	inst := &Installation{
		ID:                  raw.ID,
		AppID:               raw.AppID,
		AccountLogin:        raw.Target.Login,
		RepositorySelection: raw.RepositorySelection,
		Suspended:           raw.SuspendedAt != nil,
		CreatedAt:           raw.CreatedAt,
	}
	if inst.RepositorySelection == "" {
		inst.RepositorySelection = "selected"
	}
	return inst, nil
}

// ListInstallationRepos returns the full_name list an installation
// access token can see — used after the install callback to seed the
// registry's repo allowlist.
func ListInstallationRepos(ctx context.Context, client *http.Client, apiBase, token string) ([]string, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	url := strings.TrimSuffix(apiBase, "/") + "/installation/repositories?per_page=100"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list installation repos: status %d", resp.StatusCode)
	}
	var out struct {
		Repositories []struct {
			FullName string `json:"full_name"`
		} `json:"repositories"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(out.Repositories))
	for _, r := range out.Repositories {
		names = append(names, r.FullName)
	}
	return names, nil
}

// InstallationForRepo resolves a repo full_name (any case) to its
// installation id across a set of installations. "all"-selection
// installs match on account login; suspended installs never resolve.
func InstallationForRepo(repo string, installations []Installation) (int64, bool) {
	repo = strings.ToLower(strings.TrimSpace(repo))
	owner := strings.SplitN(repo, "/", 2)[0]
	for _, inst := range installations {
		if inst.Suspended || inst.ID == 0 {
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
