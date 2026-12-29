package cp

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/creova-gif/smallcloud/pkg/githubapp"
)

// GitHub App registry on the hosted CP (EXP-F P2,
// docs/designs/expfg-github-app.md). Each org that completes the
// manifest flow gets its own GitHub App — created by GitHub from the
// manifest we return — and CP holds its credentials so hosted daemons
// receive short-lived installation tokens via /v1/daemons/github-token
// without ever seeing the App private key.
//
// Flow: GET /v1/github-app/manifest (account-authed) → customer POSTs
// the manifest to github.com/apps/new → GitHub redirects to
// /v1/github-app/callback?code=…&state=… → CP exchanges the code for
// App credentials → GET /v1/github-app/install 302s to GitHub's
// install page → /v1/github-app/install/callback records the
// installation. installation* webhooks keep the repo registry fresh.

// OrgGitHubApp is one org's App record: credentials from the manifest
// conversion plus the installation registry token vending resolves
// against. Persisted in cp_state alongside buckets — same secrecy
// posture as managed-bucket credentials.
type OrgGitHubApp struct {
	OrgID         string                            `json:"org_id"`
	AppID         int64                             `json:"app_id"`
	Slug          string                            `json:"slug"`
	ClientID      string                            `json:"client_id"`
	ClientSecret  string                            `json:"client_secret"`
	WebhookSecret string                            `json:"webhook_secret"`
	PEM           string                            `json:"pem"` // App RSA private key — never leaves CP
	Installations map[string]githubapp.Installation `json:"installations,omitempty"`
	TokenVends    int64                             `json:"token_vends,omitempty"` // daemon token pulls — usage signal
	CreatedAt     string                            `json:"created_at"`
	UpdatedAt     string                            `json:"updated_at"`
}

// GitHubAppFor returns the org's App record, or nil.
func (s *Store) GitHubAppFor(orgID string) *OrgGitHubApp {
	s.mu.Lock()
	defer s.mu.Unlock()
	app, ok := s.githubApps[orgID]
	if !ok {
		return nil
	}
	out := app
	return &out
}

// GitHubAppByAppID finds the org whose App has this GitHub app_id —
// webhook deliveries carry app_id in the installation payload, which
// is how installation events find their org.
func (s *Store) GitHubAppByAppID(appID int64) *OrgGitHubApp {
	if appID == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, app := range s.githubApps {
		if app.AppID == appID {
			out := app
			return &out
		}
	}
	return nil
}

// NoteGitHubTokenVend counts a daemon token pull — the usage signal
// for the hosted credential path (EXP-F tail metrics).
func (s *Store) NoteGitHubTokenVend(orgID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	app, ok := s.githubApps[orgID]
	if !ok {
		return
	}
	app.TokenVends++
	app.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	s.githubApps[orgID] = app
	_ = s.persistLocked()
}

// SetGitHubApp upserts an org's App record (manifest callback).
func (s *Store) SetGitHubApp(app OrgGitHubApp) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.githubApps == nil {
		s.githubApps = make(map[string]OrgGitHubApp)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if app.CreatedAt == "" {
		app.CreatedAt = now
	}
	app.UpdatedAt = now
	s.githubApps[app.OrgID] = app
	return s.persistLocked()
}

// UpsertGitHubInstallation records or updates an installation for the
// org's App. repos==nil keeps the existing repo list; non-nil replaces
// it. deleted=true removes the record.
func (s *Store) UpsertGitHubInstallation(orgID string, inst githubapp.Installation, repos []string, deleted bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	app, ok := s.githubApps[orgID]
	if !ok {
		return fmt.Errorf("org %s has no GitHub App", orgID)
	}
	if app.Installations == nil {
		app.Installations = make(map[string]githubapp.Installation)
	}
	key := strconv.FormatInt(inst.ID, 10)
	if deleted {
		delete(app.Installations, key)
	} else {
		if repos != nil {
			inst.RepoFullNames = repos
		} else if old, ok := app.Installations[key]; ok {
			inst.RepoFullNames = old.RepoFullNames
		}
		s.githubApps[orgID] = app
		app.Installations[key] = inst
		s.githubApps[orgID] = app
		return s.persistLocked()
	}
	s.githubApps[orgID] = app
	return s.persistLocked()
}

// MergeGitHubInstallationRepos applies an installation_repositories
// delta to the org's record.
func (s *Store) MergeGitHubInstallationRepos(orgID string, inst githubapp.Installation, delta []string, add bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	app, ok := s.githubApps[orgID]
	if !ok {
		return fmt.Errorf("org %s has no GitHub App", orgID)
	}
	if app.Installations == nil {
		app.Installations = make(map[string]githubapp.Installation)
	}
	key := strconv.FormatInt(inst.ID, 10)
	cur := app.Installations[key]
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
	app.Installations[key] = inst
	s.githubApps[orgID] = app
	return s.persistLocked()
}

// GitHubInstallationForRepo resolves repo → installation id within the
// org's App registry (same rules as the daemon's local registry).
func (s *Store) GitHubInstallationForRepo(orgID, repo string) (int64, bool) {
	app := s.GitHubAppFor(orgID)
	if app == nil || len(app.Installations) == 0 {
		return 0, false
	}
	insts := make([]githubapp.Installation, 0, len(app.Installations))
	for _, inst := range app.Installations {
		insts = append(insts, inst)
	}
	return githubapp.InstallationForRepo(repo, insts)
}

// --- server wiring ------------------------------------------------------

// GitHubAppConfig wires the hosted GitHub App flow. APIBase defaults
// to https://api.github.com; PublicURL is the CP's externally
// reachable base (manifest redirect_url + webhook hook target);
// ClientID/ClientSecret are the CP's own GitHub OAuth app credentials
// used to authenticate /app-manifests/{code}/conversions.
type GitHubAppConfig struct {
	APIBase      string
	PublicURL    string
	ClientID     string
	ClientSecret string
}

// pendingFlow is an in-flight manifest/install round-trip nonce →
// the account+org it was issued to. Short-lived, in-memory only — a
// CP restart just means the customer restarts the flow.
type pendingFlow struct {
	OrgID     string
	AccountID string
	Kind      string // "manifest" | "install"
	Expires   time.Time
}

// SetGitHubAppConfig enables the manifest/install/token-vending flow.
// Pass a zero config to leave it disabled (endpoints 503).
func (s *Server) SetGitHubAppConfig(cfg GitHubAppConfig) {
	s.ghMu.Lock()
	defer s.ghMu.Unlock()
	s.githubAPI = strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if s.githubAPI == "" {
		s.githubAPI = "https://api.github.com"
	}
	s.githubPublic = strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	s.ghClientID = strings.TrimSpace(cfg.ClientID)
	s.ghClientSecret = strings.TrimSpace(cfg.ClientSecret)
	s.githubHTTP = &http.Client{Timeout: 15 * time.Second}
	if s.minters == nil {
		s.minters = make(map[string]*githubapp.Minter)
	}
	if s.pending == nil {
		s.pending = make(map[string]pendingFlow)
	}
}

// githubAppReady reports whether the manifest flow is configured.
func (s *Server) githubAppReady() bool {
	s.ghMu.Lock()
	defer s.ghMu.Unlock()
	return s.githubPublic != "" && s.ghClientID != "" && s.ghClientSecret != "" && s.githubHTTP != nil
}

// minterForApp returns (building + caching) the installation-token
// minter for an org's App record. nil when creds are unusable.
func (s *Server) minterForApp(app *OrgGitHubApp) *githubapp.Minter {
	if app == nil {
		return nil
	}
	s.ghMu.Lock()
	defer s.ghMu.Unlock()
	if m, ok := s.minters[app.OrgID]; ok {
		return m
	}
	creds := githubapp.CredentialsFromPEM(app.AppID, app.PEM)
	var m *githubapp.Minter
	if creds != nil {
		m = githubapp.NewMinter(creds, s.githubAPI, s.githubHTTP)
	}
	s.minters[app.OrgID] = m
	return m
}

// issuePendingFlow mints a nonce bound to account+org for the
// manifest/install round-trips.
func (s *Server) issuePendingFlow(accountID, orgID, kind string) string {
	s.ghMu.Lock()
	defer s.ghMu.Unlock()
	nonce := newID("ghflow")
	s.pending[nonce] = pendingFlow{OrgID: orgID, AccountID: accountID, Kind: kind,
		Expires: time.Now().Add(15 * time.Minute)}
	// Opportunistic sweep — pending flows are tiny; this keeps the map
	// bounded without a goroutine.
	for k, p := range s.pending {
		if time.Now().After(p.Expires) {
			delete(s.pending, k)
		}
	}
	return nonce
}

// consumePendingFlow validates and removes a nonce. Returns the flow
// or nil — a missing/expired/wrong-kind nonce all fail closed.
func (s *Server) consumePendingFlow(nonce, kind string) *pendingFlow {
	s.ghMu.Lock()
	defer s.ghMu.Unlock()
	p, ok := s.pending[nonce]
	if !ok || p.Kind != kind || time.Now().After(p.Expires) {
		return nil
	}
	delete(s.pending, nonce)
	return &p
}

// handleGitHubAppManifest returns the app manifest the customer POSTs
// to github.com/apps/new. The state nonce rides inside redirect_url so
// the callback can bind the created App back to this org+account.
func (s *Server) handleGitHubAppManifest(w http.ResponseWriter, r *http.Request) {
	if !s.githubAppReady() {
		writeErr(w, http.StatusServiceUnavailable, "github app flow not configured")
		return
	}
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	orgRef := strings.TrimSpace(r.URL.Query().Get("org"))
	if orgRef == "" {
		writeErr(w, http.StatusBadRequest, "org required")
		return
	}
	org := s.store.OrgForAccount(acct.ID, orgRef)
	if org == nil {
		writeErr(w, http.StatusNotFound, "org not found")
		return
	}
	nonce := s.issuePendingFlow(acct.ID, org.ID, "manifest")
	// GitHub rejects manifest redirect_urls that carry a query string —
	// it appends ?code=…&state=… itself. The nonce therefore rides in
	// the path; the callback route is /v1/github-app/callback/{state}.
	callback := s.githubPublicURL() + "/v1/github-app/callback/" + url.PathEscape(nonce)
	name := appManifestName(org.Name)
	manifest := map[string]any{
		"name": name,
		"url":  s.githubPublicURL(),
		"hook_attributes": map[string]any{
			"url":    s.githubPublicURL() + "/v1/webhooks/github",
			"active": true,
		},
		"redirect_url": callback,
		// Post-install redirect: GitHub appends ?installation_id=&state=
		// (state echoes the /installations/new?state= nonce). Without
		// setup_url the install callback endpoint is unreachable.
		"setup_url": s.githubPublicURL() + "/v1/github-app/install/callback",
		"public":    false,
		// Least-privilege set (EXP-F tail audit): tarball fetches need
		// contents:read only — smallcloud never pushes to customer
		// repos. Commit statuses need statuses:write. PR preview
		// comments go through the issue-comments API, which requires
		// issues:write (pull_requests perms do NOT cover comments).
		// metadata:read is mandatory on every GitHub App.
		"default_permissions": map[string]string{
			"contents": "read",
			"statuses": "write",
			"issues":   "write",
			"metadata": "read",
		},
		"default_events": []string{"push", "installation", "installation_repositories"},
	}
	writeJSON(w, http.StatusOK, map[string]any{"manifest": manifest})
}

// handleGitHubAppCallback is GitHub's redirect target after the
// customer creates the App from the manifest. Unauthenticated by
// necessity — the state nonce is the binding.
func (s *Server) handleGitHubAppCallback(w http.ResponseWriter, r *http.Request) {
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	// The nonce rides in the path — GitHub forbids query strings in
	// manifest redirect_url. Query ?state= is still accepted so older
	// manifests (pre-fix) keep working during rollout.
	state := strings.TrimSpace(r.PathValue("state"))
	if state == "" {
		state = strings.TrimSpace(r.URL.Query().Get("state"))
	}
	if code == "" || state == "" {
		writeErr(w, http.StatusBadRequest, "code and state required")
		return
	}
	flow := s.consumePendingFlow(state, "manifest")
	if flow == nil {
		writeErr(w, http.StatusBadRequest, "invalid or expired state")
		return
	}
	res, err := githubapp.ExchangeManifestCode(r.Context(), s.githubHTTPClient(),
		s.githubAPIBase(), s.ghClientIDValue(), s.ghClientSecretValue(), code)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "manifest code exchange failed: "+err.Error())
		return
	}
	app := OrgGitHubApp{
		OrgID:         flow.OrgID,
		AppID:         res.AppID,
		Slug:          res.Slug,
		ClientID:      res.ClientID,
		ClientSecret:  res.ClientSecret,
		WebhookSecret: res.WebhookSecret,
		PEM:           res.PEM,
	}
	if app.Installations == nil {
		app.Installations = make(map[string]githubapp.Installation)
	}
	// A re-run replaces the record wholesale — new app id, fresh
	// (empty) installation registry; stale minter cache must not
	// survive the credential swap.
	s.ghMu.Lock()
	delete(s.minters, flow.OrgID)
	s.ghMu.Unlock()
	if err := s.store.SetGitHubApp(app); err != nil {
		writeErr(w, http.StatusInternalServerError, "persist failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"app_id":      app.AppID,
		"slug":        app.Slug,
		"install_url": "https://github.com/apps/" + app.Slug + "/installations/new",
	})
}

// handleGitHubAppInstall 302s the account to GitHub's install page for
// the org's App, carrying an install nonce for the callback.
func (s *Server) handleGitHubAppInstall(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	orgRef := strings.TrimSpace(r.URL.Query().Get("org"))
	if orgRef == "" {
		writeErr(w, http.StatusBadRequest, "org required")
		return
	}
	org := s.store.OrgForAccount(acct.ID, orgRef)
	if org == nil {
		writeErr(w, http.StatusNotFound, "org not found")
		return
	}
	app := s.store.GitHubAppFor(org.ID)
	if app == nil || app.Slug == "" {
		writeErr(w, http.StatusNotFound, "org has no GitHub App — complete the manifest flow first")
		return
	}
	nonce := s.issuePendingFlow(acct.ID, org.ID, "install")
	http.Redirect(w, r, "https://github.com/apps/"+app.Slug+
		"/installations/new?state="+url.QueryEscape(nonce), http.StatusFound)
}

// handleGitHubAppInstallCallback is GitHub's redirect after the
// customer picks repos on the install page. It records the
// installation in the org's registry — seeding repo names for
// "selected" installs — so token vending can resolve repo→installation.
func (s *Server) handleGitHubAppInstallCallback(w http.ResponseWriter, r *http.Request) {
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	instIDStr := strings.TrimSpace(r.URL.Query().Get("installation_id"))
	if state == "" || instIDStr == "" {
		writeErr(w, http.StatusBadRequest, "state and installation_id required")
		return
	}
	flow := s.consumePendingFlow(state, "install")
	if flow == nil {
		writeErr(w, http.StatusBadRequest, "invalid or expired state")
		return
	}
	instID, err := strconv.ParseInt(instIDStr, 10, 64)
	if err != nil || instID <= 0 {
		writeErr(w, http.StatusBadRequest, "bad installation_id")
		return
	}
	app := s.store.GitHubAppFor(flow.OrgID)
	if app == nil {
		writeErr(w, http.StatusNotFound, "org has no GitHub App")
		return
	}
	minter := s.minterForApp(app)
	if minter == nil {
		writeErr(w, http.StatusInternalServerError, "app credentials unusable")
		return
	}
	inst, err := minter.DescribeInstallation(r.Context(), instID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "describe installation failed: "+err.Error())
		return
	}
	inst.AppID = app.AppID
	// "selected" installs need the repo allowlist; "all" covers the
	// whole account so names are unnecessary.
	if inst.RepositorySelection != "all" {
		tok, _, err := minter.TokenFor(r.Context(), instID)
		if err == nil {
			if repos, err := githubapp.ListInstallationRepos(r.Context(), s.githubHTTPClient(), s.githubAPIBase(), tok); err == nil {
				inst.RepoFullNames = repos
			}
		}
	}
	if err := s.store.UpsertGitHubInstallation(flow.OrgID, *inst, inst.RepoFullNames, false); err != nil {
		writeErr(w, http.StatusInternalServerError, "persist failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"installation_id":      inst.ID,
		"account":              inst.AccountLogin,
		"repository_selection": inst.RepositorySelection,
		"repos":                len(inst.RepoFullNames),
	})
}

// handleDaemonGitHubToken lets a linked daemon pull a repo-scoped App
// installation token — the hosted-daemon credential path. The CP mints
// on demand; the App private key never leaves the CP. Daemon-authed
// like /v1/daemons/bucket; only orgs that completed the manifest flow
// have anything to vend.
func (s *Server) handleDaemonGitHubToken(w http.ResponseWriter, r *http.Request) {
	d, err := s.daemonAuth(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	repo := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("repo")))
	if repo == "" || !strings.Contains(repo, "/") {
		writeErr(w, http.StatusBadRequest, "repo=owner/name required")
		return
	}
	app := s.store.GitHubAppFor(d.OrgID)
	if app == nil {
		writeErr(w, http.StatusNotFound, "org has no GitHub App")
		return
	}
	instID, ok := s.store.GitHubInstallationForRepo(d.OrgID, repo)
	if !ok {
		writeErr(w, http.StatusNotFound, "no installation covers repo")
		return
	}
	minter := s.minterForApp(app)
	if minter == nil {
		writeErr(w, http.StatusInternalServerError, "app credentials unusable")
		return
	}
	tok, exp, err := minter.TokenFor(r.Context(), instID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, "token mint failed")
		return
	}
	s.store.NoteGitHubTokenVend(d.OrgID)
	writeJSON(w, http.StatusOK, map[string]any{
		"token":      tok,
		"expires_at": exp.UTC().Format(time.RFC3339),
	})
}

// applyGitHubAppEvent feeds installation webhook deliveries into the
// CP registry. Returns true when the event belonged to a registered
// App (caller should ack without relaying to daemons — these events
// carry no repository binding anyway). Unknown app_ids fall through
// to the normal relay path.
func (s *Server) applyGitHubAppEvent(eventType string, body []byte) bool {
	inst, repos, action, ok := githubapp.ParseInstallationEvent(eventType, body)
	if !ok || inst.AppID == 0 {
		return false
	}
	app := s.store.GitHubAppByAppID(inst.AppID)
	if app == nil {
		return false
	}
	var err error
	switch action {
	case "created", "suspended", "unsuspended":
		repoArg := repos
		if action != "created" {
			repoArg = nil // suspend/unsuspend keep the repo list
		}
		err = s.store.UpsertGitHubInstallation(app.OrgID, inst, repoArg, false)
	case "deleted":
		err = s.store.UpsertGitHubInstallation(app.OrgID, inst, nil, true)
	case "repos_added":
		err = s.store.MergeGitHubInstallationRepos(app.OrgID, inst, repos, true)
	case "repos_removed":
		err = s.store.MergeGitHubInstallationRepos(app.OrgID, inst, repos, false)
	}
	_ = err // persist failures surface via Store.PersistErr/healthz
	return true
}

// --- small helpers ------------------------------------------------------

func (s *Server) githubAPIBase() string {
	s.ghMu.Lock()
	defer s.ghMu.Unlock()
	if s.githubAPI == "" {
		return "https://api.github.com"
	}
	return s.githubAPI
}

func (s *Server) githubPublicURL() string {
	s.ghMu.Lock()
	defer s.ghMu.Unlock()
	return s.githubPublic
}

func (s *Server) ghClientIDValue() string {
	s.ghMu.Lock()
	defer s.ghMu.Unlock()
	return s.ghClientID
}

func (s *Server) ghClientSecretValue() string {
	s.ghMu.Lock()
	defer s.ghMu.Unlock()
	return s.ghClientSecret
}

func (s *Server) githubHTTPClient() *http.Client {
	s.ghMu.Lock()
	defer s.ghMu.Unlock()
	return s.githubHTTP
}

// appManifestName renders a GitHub-safe app name (≤34 chars, slug-safe)
// from the org name — manifest names must be unique across GitHub, so
// collisions surface as conversion errors rather than silent reuse.
func appManifestName(orgName string) string {
	var b strings.Builder
	b.WriteString("smallcloud-")
	lastDash := false
	for _, r := range strings.ToLower(orgName) {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if ok {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > len("smallcloud-") {
			b.WriteByte('-')
			lastDash = true
		}
	}
	name := strings.Trim(b.String(), "-")
	if len(name) > 34 {
		name = strings.TrimRight(name[:34], "-")
	}
	if name == "" || name == "smallcloud" {
		name = "smallcloud-app"
	}
	return name
}
