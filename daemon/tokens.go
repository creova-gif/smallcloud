package daemon

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TokenRecord is a scoped credential (EXP-B). Only the secret's sha256
// persists — the plaintext is shown once at mint, so state.json never
// holds usable credentials.
type TokenRecord struct {
	ID           string `json:"id"`
	Label        string `json:"label,omitempty"`
	OrgScope     string `json:"org_scope"` // "*" = admin
	AppScope     string `json:"app_scope,omitempty"`
	SecretSHA256 string `json:"secret_sha256"`
	CreatedAt    string `json:"created_at"`
	Revoked      bool   `json:"revoked,omitempty"`
	// Relay marks CP-installed relay credentials (cloud link). They are
	// excluded from the open-mode check — a linked daemon with no user
	// tokens must stay operable — and revoked on unlink/relink.
	Relay bool `json:"relay,omitempty"`
}

// TokenScope is the enforcement view attached to the request context.
type TokenScope struct {
	Admin   bool
	OrgID   string
	AppName string
	TokenID string
}

var ErrTokenRevoked = errors.New("token revoked")
var ErrTokenNotFound = errors.New("token not found")

type scopeContextKey struct{}

// ScopeFromContext returns the caller's scope; nil = no scoped token
// presented (local mode or legacy env bearer — treated as admin upstream).
func ScopeFromContext(r *http.Request) *TokenScope {
	if s, ok := r.Context().Value(scopeContextKey{}).(*TokenScope); ok {
		return s
	}
	return nil
}

func mintSecret() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "sc_" + hex.EncodeToString(buf), nil
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// MintToken creates a scoped credential. orgScope "" → "*". The returned
// secret is the only time it's visible.
func (d *Daemon) MintToken(label, orgScope, appScope string) (TokenRecord, string, error) {
	if orgScope == "" {
		orgScope = "*"
	}
	if appScope != "" && orgScope == "*" {
		return TokenRecord{}, "", errors.New("app_scope requires a concrete org_scope")
	}
	if orgScope != "*" {
		if err := validateTenantSlugs(orgScope, "a1"); err != nil {
			return TokenRecord{}, "", fmt.Errorf("org_scope: %w", err)
		}
	}
	if appScope != "" {
		if err := validateTenantSlugs("a1", appScope); err != nil {
			return TokenRecord{}, "", fmt.Errorf("app_scope: %w", err)
		}
	}
	secret, err := mintSecret()
	if err != nil {
		return TokenRecord{}, "", err
	}
	rec := TokenRecord{
		ID:           "tok_" + secret[4:16],
		Label:        strings.TrimSpace(label),
		OrgScope:     orgScope,
		AppScope:     appScope,
		SecretSHA256: hashSecret(secret),
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	d.tokensMu.Lock()
	if d.tokens == nil {
		d.tokens = make(map[string]TokenRecord)
	}
	d.tokens[rec.ID] = rec
	d.tokensMu.Unlock()
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "token_minted", OrgID: orgScope, AppName: appScope,
		Detail: fmt.Sprintf("id=%s label=%s", rec.ID, rec.Label)})
	return rec, secret, nil
}

// RevokeToken disables a credential by ID.
func (d *Daemon) RevokeToken(id string) error {
	d.tokensMu.Lock()
	rec, ok := d.tokens[id]
	if !ok {
		d.tokensMu.Unlock()
		return fmt.Errorf("%w: %s", ErrTokenNotFound, id)
	}
	rec.Revoked = true
	d.tokens[id] = rec
	d.tokensMu.Unlock()
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "token_revoked", Detail: "id=" + id})
	return nil
}

// ListTokens returns records without secrets.
func (d *Daemon) ListTokens() []TokenRecord {
	d.tokensMu.RLock()
	defer d.tokensMu.RUnlock()
	out := make([]TokenRecord, 0, len(d.tokens))
	for _, t := range d.tokens {
		out = append(out, t)
	}
	return out
}

// LookupToken resolves a presented secret to its scope.
func (d *Daemon) LookupToken(secret string) (*TokenScope, error) {
	want := hashSecret(secret)
	d.tokensMu.RLock()
	defer d.tokensMu.RUnlock()
	for _, t := range d.tokens {
		if subtle.ConstantTimeCompare([]byte(t.SecretSHA256), []byte(want)) != 1 {
			continue
		}
		if t.Revoked {
			return nil, ErrTokenRevoked
		}
		return &TokenScope{Admin: t.OrgScope == "*", OrgID: t.OrgScope, AppName: t.AppScope, TokenID: t.ID}, nil
	}
	return nil, nil
}

// --- scope enforcement -----------------------------------------------

// hasUserTokens reports whether any live, non-relay scoped token exists.
// Relay credentials arrive via cloud link, not user action, so they must
// not flip a tokenless daemon into auth-required mode — the operator
// would hold no credential to present and be locked out.
func (d *Daemon) hasUserTokens() bool {
	d.tokensMu.RLock()
	defer d.tokensMu.RUnlock()
	for _, t := range d.tokens {
		if !t.Relay && !t.Revoked {
			return true
		}
	}
	return false
}

// targetCandidates collects every org/app pair a request could act on.
// Handlers disagree about which source is authoritative — mux path
// values, query params ("app" vs "app_name"), or JSON body fields
// (top-level org_id/app_name vs config.app.*) — so scoped authorization
// gathers all of them and requires the scope to cover every candidate;
// any disagreement fails closed.
func targetCandidates(r *http.Request) (orgs, apps []string) {
	add := func(org, app string) {
		if org != "" {
			orgs = append(orgs, org)
		}
		if app != "" {
			apps = append(apps, app)
		}
	}
	// Path-scoped routes (/v1/apps/{org}/{app}/...): PathValue is
	// authoritative — handlers read it and nothing else can disagree.
	// (Empty under middleware outside mux dispatch → parse positionally;
	// org names are slugs, so the segments are safe.)
	if orgID := r.PathValue("org"); orgID != "" {
		return []string{orgID}, []string{r.PathValue("app")}
	}
	if segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/"); len(segs) >= 4 && segs[0] == "v1" && segs[1] == "apps" {
		return []string{segs[2]}, []string{segs[3]}
	}
	q := r.URL.Query()
	if orgID := q.Get("org_id"); orgID != "" {
		orgs = append(orgs, orgID)
	}
	// Handlers grew two spellings for the app param; both are candidates.
	for _, key := range []string{"app_name", "app"} {
		if appName := q.Get(key); appName != "" {
			apps = append(apps, appName)
		}
	}
	if r.Body == nil || r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodDelete {
		return orgs, apps
	}
	if r.ContentLength > maxRequestBodyBytes {
		// decodeJSONBody rejects this anyway — skip the peek instead of
		// buffering a body no handler will accept.
		return orgs, apps
	}
	// decodeJSONBody accepts any Content-Type — gating the peek on
	// "json" would let a mutation smuggle its real target in a body the
	// authorizer never inspected (e.g. application/octet-stream carrying
	// JSON the handler still decodes).
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodyBytes))
	if err != nil || len(body) == 0 {
		return orgs, apps
	}
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	var peek struct {
		OrgID   string `json:"org_id"`
		AppName string `json:"app_name"`
		App     string `json:"app"`
		Config  struct {
			App struct {
				OrgID string `json:"org_id"`
				Name  string `json:"name"`
			} `json:"app"`
		} `json:"config"`
	}
	if err := json.Unmarshal(body, &peek); err == nil {
		// deployRequest ignores top-level org fields and deploys into
		// config.app.*; preview/bindings/meter/rollback read the
		// top-level pair. Collecting every identity the body carries —
		// including ones a given handler ignores — is what stops a
		// scoped token from authorizing as one tenant and mutating
		// another through padding.
		add(peek.OrgID, peek.AppName)
		if peek.App != "" {
			apps = append(apps, peek.App)
		}
		add(peek.Config.App.OrgID, peek.Config.App.Name)
	}
	return orgs, apps
}

// queryAppParam resolves the app slug from either query spelling —
// "app_name" is canonical, "app" the alias several handlers grew
// independently. Scope extraction treats both as candidates, so a
// request naming two different apps already fails closed for
// app-scoped tokens; for everyone else the canonical spelling wins.
func queryAppParam(q url.Values) string {
	if v := q.Get("app_name"); v != "" {
		return v
	}
	return q.Get("app")
}

// scopedOrgRoutes is the allowlist of org-level routes a scoped (non-admin)
// token may reach once its org check passes. Everything else — nodes,
// rollover, backup/restore bundles, prune, drill, org-quota, cloud link,
// canary reconcile — is admin-only: a scoped token must never turn an
// org_id parameter into operator reach. Path-scoped /v1/apps/{org}/{app}
// routes are handled separately (org+app already proven).
var scopedOrgRoutes = map[string]bool{
	"GET /v1/apps": true, "DELETE /v1/apps": true,
	"GET /v1/status": true, "GET /v1/logs": true, "GET /v1/events": true,
	"GET /metrics":     true,
	"POST /v1/deploy":  true,
	"POST /v1/preview": true, "DELETE /v1/preview": true, "GET /v1/previews": true,
	"POST /v1/rollback": true, "POST /v1/canary": true,
	"POST /v1/meter": true,
	"GET /v1/alerts": true, "POST /v1/alerts": true, "DELETE /v1/alerts": true,
	"GET /v1/alert-channels": true, "PUT /v1/alert-channels": true, "DELETE /v1/alert-channels": true,
	"GET /v1/bindings": true, "PUT /v1/bindings": true, "DELETE /v1/bindings": true,
	"GET /v1/internal/deploy-spec": true, // CP relay → edge replica spec (ADR-014)
	"POST /v1/internal/demote":     true, // CP relay → fenced-primary demotion (ADR-016)
	"GET /v1/export":               true, // org offboarding bundle — own-org data only
	"GET /v1/tokens":               true, "PUT /v1/tokens": true, "DELETE /v1/tokens": true,
}

// authorize enforces a resolved scope against the request's target.
// Org-less requests are admin-only for scoped tokens except the filtered
// app list and the token endpoints (which bind to the caller's own scope
// in-handler) — returns false → 403.
func authorize(r *http.Request, scope *TokenScope) bool {
	if scope == nil || scope.Admin {
		return true
	}
	orgs, apps := targetCandidates(r)
	if len(orgs) == 0 {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/apps" {
			return true // response filtered by handleListApps
		}
		return r.URL.Path == "/v1/tokens"
	}
	for _, orgID := range orgs {
		if orgID != scope.OrgID {
			return false
		}
	}
	if scope.AppName != "" {
		if len(apps) == 0 {
			return false
		}
		for _, appName := range apps {
			if appName != scope.AppName {
				return false
			}
		}
	}
	// Path-scoped app routes already proved org+app above — but an
	// app-scoped deploy credential must not read secrets or mutate the
	// access gate: env/reveal returns every env value in plaintext,
	// shares mint gate-bypass tokens, visibility flips the gate, and
	// restore overwrites data. Those need org scope.
	if strings.HasPrefix(r.URL.Path, "/v1/apps/") {
		if scope.AppName != "" {
			for _, suffix := range []string{"/env/reveal", "/visibility", "/restore", "/shares"} {
				if strings.HasSuffix(r.URL.Path, suffix) {
					return false
				}
			}
		}
		return true
	}
	return scopedOrgRoutes[r.Method+" "+r.URL.Path]
}
