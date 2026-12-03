package daemon

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// maxShareTokens bounds live share tokens per app — see handleMintShare.
const maxShareTokens = 256

// mintShareToken returns a raw sc_share_* token (shown once) and its
// sha256 hash for storage. Raw tokens never persist.
func mintShareToken() (raw, hash string, err error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	raw = "sc_share_" + hex.EncodeToString(buf)
	sum := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(sum[:]), nil
}

func hashShareToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func shareTokenValid(hashes []string, raw string) bool {
	if raw == "" {
		return false
	}
	h := hashShareToken(raw)
	for _, stored := range hashes {
		if subtle.ConstantTimeCompare([]byte(h), []byte(stored)) == 1 {
			return true
		}
	}
	return false
}

// presentedShareToken pulls a share token from the sc_key cookie, the
// Authorization header (forward_auth passes it through), or the ?key=
// query param used by share links.
func presentedShareToken(r *http.Request) string {
	if c, err := r.Cookie("sc_key"); err == nil {
		return c.Value
	}
	if p := presentedCredential(r); strings.HasPrefix(p, "sc_share_") {
		return p
	}
	return r.URL.Query().Get("key")
}

// handleGate is the forward_auth target for private apps: 204 when the app
// is public or the presented share token is valid, 401 otherwise. A valid
// ?key= param gets a redirect + cookie so the token leaves the URL.
// Unauthenticated by design (isPublicRoute prefix /v1/gate/) — it *is* the
// auth check.
func (d *Daemon) handleGate(w http.ResponseWriter, r *http.Request) {
	orgID, appName := r.PathValue("org"), r.PathValue("app")
	d.metaMu.RLock()
	meta, ok := d.appMeta[tenantKey(orgID, appName)]
	d.metaMu.RUnlock()
	if !ok || meta.Visibility != "private" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	token := presentedShareToken(r)
	if !shareTokenValid(meta.ShareHashes, token) {
		d.audit.Record(AuditEvent{Type: "gate_reject", OrgID: orgID, AppName: appName})
		writeHTTPError(w, http.StatusUnauthorized, "share token required")
		return
	}
	if q := r.URL.Query(); q.Get("key") != "" {
		// Under Caddy forward_auth r.URL is the gate URI, not the app's —
		// the original request URI arrives in X-Forwarded-Uri.
		target := r.Header.Get("X-Forwarded-Uri")
		// Same-origin only: the redirect target is client-influenced via
		// forward headers, so anything that isn't a local path — absolute
		// URLs, protocol-relative "//host", and backslash variants like
		// "/\evil.com" that browsers normalize to "//evil.com" — falls
		// back to the request URI.
		if target == "" || !strings.HasPrefix(target, "/") || strings.HasPrefix(target, "//") || strings.ContainsAny(target, "\\\x00\r\n") {
			target = r.URL.RequestURI()
		}
		if i := strings.IndexByte(target, '?'); i >= 0 {
			if pq, err := url.ParseQuery(target[i+1:]); err == nil {
				pq.Del("key")
				if enc := pq.Encode(); enc != "" {
					target = target[:i] + "?" + enc
				} else {
					target = target[:i]
				}
			}
		}
		// Secure only over TLS — browsers refuse Secure cookies on plain
		// HTTP, which would strand the share token after the ?key=
		// redirect strips it from the URL.
		http.SetCookie(w, &http.Cookie{
			Name: "sc_key", Value: token, Path: "/",
			HttpOnly: true, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
			SameSite: http.SameSiteLaxMode,
		})
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAppEnv lists an app's env var names — values never leave the
// daemon (they may be sealed at rest and are injected into containers).
func (d *Daemon) handleAppEnv(w http.ResponseWriter, r *http.Request) {
	orgID, appName := r.PathValue("org"), r.PathValue("app")
	if err := validateTenantSlugs(orgID, appName); err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	key := tenantKey(orgID, appName)
	d.metaMu.RLock()
	meta, ok := d.appMeta[key]
	d.metaMu.RUnlock()
	if !ok {
		writeHTTPError(w, http.StatusNotFound, "app not found")
		return
	}
	names := make([]string, 0, len(meta.Env))
	for k := range meta.Env {
		names = append(names, k)
	}
	sort.Strings(names)
	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"org_id": orgID, "app_name": appName, "env_keys": names,
	})
}

// handleUpdateAppEnv merges env vars into an app's persisted config and
// restarts containers so they take effect. Values are never audited.
func (d *Daemon) handleUpdateAppEnv(w http.ResponseWriter, r *http.Request) {
	orgID, appName := r.PathValue("org"), r.PathValue("app")
	var req struct {
		Env   map[string]string `json:"env"`
		Unset []string          `json:"unset"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	names, err := d.UpdateAppEnv(r.Context(), orgID, appName, req.Env, req.Unset)
	if err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"org_id": orgID, "app_name": appName, "env_keys": names,
	})
}

// handleRevealAppEnv returns env values to the org's authenticated caller —
// the managed-secrets reveal path. Audited as env_revealed (names only).
func (d *Daemon) handleRevealAppEnv(w http.ResponseWriter, r *http.Request) {
	orgID, appName := r.PathValue("org"), r.PathValue("app")
	if err := validateTenantSlugs(orgID, appName); err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	key := tenantKey(orgID, appName)
	d.metaMu.RLock()
	meta, ok := d.appMeta[key]
	d.metaMu.RUnlock()
	if !ok {
		writeHTTPError(w, http.StatusNotFound, "app not found")
		return
	}
	names := make([]string, 0, len(meta.Env))
	for k := range meta.Env {
		names = append(names, k)
	}
	sort.Strings(names)
	d.audit.Record(AuditEvent{Type: "env_revealed", OrgID: orgID, AppName: appName,
		Detail: "keys=" + strings.Join(names, ",")})
	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"org_id": orgID, "app_name": appName, "env": meta.Env,
	})
}

func (d *Daemon) handleSetVisibility(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Visibility string `json:"visibility"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Visibility != "public" && req.Visibility != "private" {
		writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", "visibility must be \"public\" or \"private\"")
		return
	}
	orgID, appName := r.PathValue("org"), r.PathValue("app")
	key := tenantKey(orgID, appName)
	d.metaMu.Lock()
	meta, ok := d.appMeta[key]
	if !ok {
		d.metaMu.Unlock()
		writeHTTPError(w, http.StatusNotFound, "app not found")
		return
	}
	if req.Visibility == "public" {
		meta.Visibility = ""
	} else {
		meta.Visibility = req.Visibility
	}
	d.appMeta[key] = meta
	d.metaMu.Unlock()
	d.persistNow()
	if err := d.router.Reapply(); err != nil {
		writeHTTPError(w, http.StatusBadGateway, fmt.Sprintf("reapply routes: %s", err))
		return
	}
	d.audit.Record(AuditEvent{Type: "visibility_changed", OrgID: orgID, AppName: appName, Detail: req.Visibility})
	writeHTTPJSON(w, http.StatusOK, map[string]string{"visibility": req.Visibility})
}

func (d *Daemon) handleMintShare(w http.ResponseWriter, r *http.Request) {
	orgID, appName := r.PathValue("org"), r.PathValue("app")
	key := tenantKey(orgID, appName)
	raw, hash, err := mintShareToken()
	if err != nil {
		writeHTTPError(w, http.StatusInternalServerError, err.Error())
		return
	}
	d.metaMu.Lock()
	meta, ok := d.appMeta[key]
	if !ok {
		d.metaMu.Unlock()
		writeHTTPError(w, http.StatusNotFound, "app not found")
		return
	}
	// Bound the share list: every gate check is an O(n) constant-time
	// scan and the hashes persist in state.json — uncapped mints are a
	// self-inflicted state/CPU DoS.
	if len(meta.ShareHashes) >= maxShareTokens {
		d.metaMu.Unlock()
		writeHTTPErrorCode(w, http.StatusTooManyRequests, "SHARE_LIMIT",
			fmt.Sprintf("app already has %d share tokens — revoke unused ones first", maxShareTokens))
		return
	}
	meta.ShareHashes = append(meta.ShareHashes, hash)
	d.appMeta[key] = meta
	d.metaMu.Unlock()
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "share_minted", OrgID: orgID, AppName: appName})
	writeHTTPJSON(w, http.StatusOK, map[string]string{"token": raw})
}

func (d *Daemon) handleRevokeShare(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Token string `json:"token"` // raw token or its sha256 hash
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Token == "" {
		writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", "token required")
		return
	}
	target := req.Token
	if strings.HasPrefix(target, "sc_share_") {
		target = hashShareToken(target)
	}
	orgID, appName := r.PathValue("org"), r.PathValue("app")
	key := tenantKey(orgID, appName)
	d.metaMu.Lock()
	meta, ok := d.appMeta[key]
	if !ok {
		d.metaMu.Unlock()
		writeHTTPError(w, http.StatusNotFound, "app not found")
		return
	}
	found := false
	kept := meta.ShareHashes[:0]
	for _, h := range meta.ShareHashes {
		if h == target {
			found = true
			continue
		}
		kept = append(kept, h)
	}
	if !found {
		d.metaMu.Unlock()
		writeHTTPError(w, http.StatusNotFound, errors.New("share token not found").Error())
		return
	}
	meta.ShareHashes = kept
	d.appMeta[key] = meta
	d.metaMu.Unlock()
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "share_revoked", OrgID: orgID, AppName: appName})
	w.WriteHeader(http.StatusNoContent)
}
