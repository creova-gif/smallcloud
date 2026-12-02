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

// extractTargetOrgApp derives the request's target org/app from path
// values, query params, then a buffered JSON body peek. The body is
// restored — handlers re-read it normally.
func extractTargetOrgApp(r *http.Request) (orgID, appName string) {
	orgID = r.PathValue("org")
	appName = r.PathValue("app")
	if orgID != "" {
		return
	}
	// Path-scoped routes (/v1/apps/{org}/{app}/...): PathValue is empty
	// when this runs in middleware outside mux dispatch — parse
	// positionally. Org names are slugs, so the segments are safe.
	if segs := strings.Split(strings.Trim(r.URL.Path, "/"), "/"); len(segs) >= 4 && segs[0] == "v1" && segs[1] == "apps" {
		orgID, appName = segs[2], segs[3]
		return
	}
	q := r.URL.Query()
	orgID = q.Get("org_id")
	appName = q.Get("app_name")
	if appName == "" {
		// Several org routes name the app "app" (logs, events, delete).
		appName = q.Get("app")
	}
	if orgID != "" {
		return
	}
	if r.Body == nil || r.Method == http.MethodGet || r.Method == http.MethodDelete {
		return
	}
	ct := r.Header.Get("Content-Type")
	if !strings.Contains(ct, "json") {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(body) == 0 {
		return
	}
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	var peek struct {
		OrgID   string `json:"org_id"`
		AppName string `json:"app_name"`
		Config  struct {
			App struct {
				OrgID string `json:"org_id"`
				Name  string `json:"name"`
			} `json:"app"`
		} `json:"config"`
	}
	if err := json.Unmarshal(body, &peek); err == nil {
		orgID, appName = peek.OrgID, peek.AppName
		if r.Method == http.MethodPost && r.URL.Path == "/v1/deploy" && peek.Config.App.OrgID != "" {
			// deployRequest has no top-level org fields — it ignores
			// org_id/app_name and deploys into config.app.*. Authorize
			// against the real target or a scoped token could deploy
			// into a foreign tenant by padding the ignored fields.
			orgID, appName = peek.Config.App.OrgID, peek.Config.App.Name
		} else if orgID == "" {
			// /v1/deploy nests identity under config.app.
			orgID, appName = peek.Config.App.OrgID, peek.Config.App.Name
		}
	}
	return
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
	"GET /v1/tokens": true, "PUT /v1/tokens": true, "DELETE /v1/tokens": true,
}

// authorize enforces a resolved scope against the request's target.
// Org-less requests are admin-only for scoped tokens except the filtered
// app list and the token endpoints (which bind to the caller's own scope
// in-handler) — returns false → 403.
func authorize(r *http.Request, scope *TokenScope) bool {
	if scope == nil || scope.Admin {
		return true
	}
	orgID, appName := extractTargetOrgApp(r)
	if orgID == "" {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/apps" {
			return true // response filtered by handleListApps
		}
		return r.URL.Path == "/v1/tokens"
	}
	if scope.OrgID != orgID {
		return false
	}
	if scope.AppName != "" && appName != scope.AppName {
		return false
	}
	// Path-scoped app routes already proved org+app above.
	if strings.HasPrefix(r.URL.Path, "/v1/apps/") {
		return true
	}
	return scopedOrgRoutes[r.Method+" "+r.URL.Path]
}
