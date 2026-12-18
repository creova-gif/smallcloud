package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/creova-gif/smallcloud/pkg/githubapp"
)

// GitHub App credentials (EXP-F, docs/designs/expfg-github-app.md).
// The App identity replaces the single-operator PAT for gitops fetches
// and commit statuses: customers install the App on selected repos and
// GitHub issues short-lived installation tokens scoped to exactly
// those repos. SMALLCLOUD_GIT_TOKEN remains the BYO escape hatch.
// The shared credential/JWT/token machinery lives in pkg/githubapp so
// the hosted CP (P2) and the daemon (P1, BYO) mint through one client.

// AppInstallation records one GitHub App install observed via the
// installation / installation_repositories webhook events (or manual
// registration). It is the repo→installation map the token source
// resolves against.
type AppInstallation = githubapp.Installation

// appCredentials is the operator-owned App identity (alias of the
// shared pkg type).
type appCredentials = githubapp.Credentials

// appCredentialsFromEnv resolves SMALLCLOUD_GITHUB_APP_ID and
// SMALLCLOUD_GITHUB_APP_PRIVATE_KEY (inline PEM) or
// SMALLCLOUD_GITHUB_APP_PRIVATE_KEY_FILE (path). Missing/invalid → nil.
func appCredentialsFromEnv() *appCredentials {
	return githubapp.CredentialsFromEnv()
}

// githubAppMinter mints and caches installation access tokens.
// apiBase is injectable for tests (default https://api.github.com).
type githubAppMinter = githubapp.Minter

// appToken is the cached-token form (alias).
type appToken = githubapp.Token

func newGitHubAppMinter(creds *appCredentials) *githubAppMinter {
	return githubapp.NewMinter(creds, "", nil)
}

// TokenSource resolves the best credential for a repo — App
// installation token when the repo has a known installation, else the
// PAT fallback, else "" (public repos). Best-effort: mint failures
// degrade to the PAT rather than failing the fetch.
type TokenSource interface {
	TokenFor(ctx context.Context, repo string) string
}

// gitTokenSource is the daemon's composite credential resolver.
// remote is the CP-vended token pull (EXP-F P2): consulted after the
// local App minter and before the operator PAT so hosted daemons that
// never hold the App key still get scoped tokens.
type gitTokenSource struct {
	pat     string
	minter  *githubAppMinter
	remote  func(ctx context.Context, repo string) (string, error)
	resolve func(repo string) (int64, bool) // repo → installation id
}

func (s *gitTokenSource) TokenFor(ctx context.Context, repo string) string {
	if s.minter != nil && s.resolve != nil {
		if id, ok := s.resolve(repo); ok && id > 0 {
			if tok, _, err := s.minter.TokenFor(ctx, id); err == nil && tok != "" {
				return tok
			}
		}
	}
	if s.remote != nil {
		if tok, err := s.remote(ctx, repo); err == nil && tok != "" {
			return tok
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
	d.instMu.Lock()
	insts := make([]AppInstallation, 0, len(d.installations))
	for _, inst := range d.installations {
		insts = append(insts, inst)
	}
	d.instMu.Unlock()
	return githubapp.InstallationForRepo(repo, insts)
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
	return githubapp.ParseInstallationEvent(eventType, body)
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
// status poster: App installation token → CP-vended token (hosted
// daemons) → PAT → "".
func (d *Daemon) tokenSource() TokenSource {
	return &gitTokenSource{
		pat:     strings.TrimSpace(os.Getenv("SMALLCLOUD_GIT_TOKEN")),
		minter:  d.appMinter(),
		remote:  d.cloudGitToken,
		resolve: d.installationForRepo,
	}
}

// gitTokenCacheEntry is a CP-vended installation token + its expiry.
type gitTokenCacheEntry struct {
	token     string
	expiresAt time.Time
}

// cloudGitToken pulls a repo-scoped GitHub App installation token from
// the hosted CP (EXP-F P2): GET /v1/daemons/github-token?repo=owner/repo
// authenticated with the daemon link credential. The CP holds the App
// private key and mints on demand — hosted daemons never see it.
// Results cache until exp-60s; any failure returns "" so the caller
// degrades to the PAT/unauthenticated path rather than failing fetches.
func (d *Daemon) cloudGitToken(ctx context.Context, repo string) (string, error) {
	repo = strings.ToLower(strings.TrimSpace(repo))
	if repo == "" {
		return "", nil
	}
	d.gitTokMu.Lock()
	if e, ok := d.gitTokCache[repo]; ok && time.Now().Before(e.expiresAt.Add(-60*time.Second)) {
		d.gitTokMu.Unlock()
		return e.token, nil
	}
	d.gitTokMu.Unlock()

	d.cloudMu.Lock()
	link := d.cloudLink
	d.cloudMu.Unlock()
	if link == nil {
		return "", nil // not linked — no CP to vend from
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		link.CPURL+"/v1/daemons/github-token?repo="+url.QueryEscape(repo), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+link.DaemonID+":"+link.Secret)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		// Negative-cache: uncovered repos (public, no install) would
		// otherwise cost a CP round-trip on every git fetch.
		d.gitTokMu.Lock()
		if d.gitTokCache == nil {
			d.gitTokCache = make(map[string]gitTokenCacheEntry)
		}
		d.gitTokCache[repo] = gitTokenCacheEntry{expiresAt: time.Now().Add(2 * time.Minute)}
		d.gitTokMu.Unlock()
		return "", nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("github-token status %d", resp.StatusCode)
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil || out.Token == "" {
		return "", errors.New("github-token: malformed response")
	}
	exp, _ := time.Parse(time.RFC3339, out.ExpiresAt)
	if exp.IsZero() {
		exp = time.Now().Add(time.Hour)
	}
	d.gitTokMu.Lock()
	if d.gitTokCache == nil {
		d.gitTokCache = make(map[string]gitTokenCacheEntry)
	}
	d.gitTokCache[repo] = gitTokenCacheEntry{token: out.Token, expiresAt: exp}
	d.gitTokMu.Unlock()
	return out.Token, nil
}
