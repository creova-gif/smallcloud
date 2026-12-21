package daemon

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/creova-gif/smallcloud/pkg/config"
	"github.com/creova-gif/smallcloud/pkg/detect"
)

const maxRequestBodyBytes = 1 << 20

type deployRequest struct {
	Config    config.Config `json:"config"`
	ReleaseID string        `json:"release_id"`
	SourceRef string        `json:"source_ref,omitempty"`
}

type rollbackRequest struct {
	OrgID   string `json:"org_id"`
	AppName string `json:"app_name"`
}

type meterRequest struct {
	OrgID         string  `json:"org_id"`
	AppName       string  `json:"app_name"`
	DeltaUSD      float64 `json:"delta_usd"`
	MaxMonthlyUSD float64 `json:"max_monthly_usd"`
}

type rolloverRequest struct {
	Timestamp time.Time `json:"timestamp"`
	Force     bool      `json:"force,omitempty"`
}

type canaryRequest struct {
	OrgID        string `json:"org_id"`
	AppName      string `json:"app_name"`
	CanaryWeight int    `json:"canary_weight"`
}

type canaryReconcileRequest struct {
	OrgID      string `json:"org_id"`
	AppName    string `json:"app_name"`
	HealthPath string `json:"health_path"`
	TimeoutMs  int    `json:"timeout_ms"`
}

type orgQuotaRequest struct {
	OrgID         string  `json:"org_id"`
	MaxMonthlyUSD float64 `json:"max_monthly_usd"`
}

type pruneRequest struct {
	OrgID    string `json:"org_id"`
	AppName  string `json:"app_name"`
	KeepLast int    `json:"keep_last"`
}

type nodeHeartbeatRequest struct {
	ID         string `json:"id"`
	ActiveApps int    `json:"active_apps"`
}

func (d *Daemon) Handler() http.Handler {
	return d.HandlerWithAuth(os.Getenv("SMALLCLOUD_API_TOKEN"))
}

func (d *Daemon) HandlerWithAuth(token string) http.Handler {
	startedAt := time.Now().UTC()
	metrics := &HTTPMetrics{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", d.handleUI)
	mux.HandleFunc("GET /ui", d.handleUI)
	mux.HandleFunc("GET /healthz", d.handleHealthz)
	mux.HandleFunc("GET /readyz", d.handleReadyz)
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		d.writeMetrics(w, metrics, startedAt, r.URL.Query().Get("org_id"))
	})
	mux.HandleFunc("POST /v1/deploy", d.handleDeploy)
	mux.HandleFunc("POST /v1/preview", d.handlePreviewDeploy)
	mux.HandleFunc("DELETE /v1/preview", d.handlePreviewDelete)
	mux.HandleFunc("GET /v1/previews", d.handlePreviewList)
	mux.HandleFunc("PUT /v1/apps/{org}/{app}/source", d.handleUploadSource)
	mux.HandleFunc("PUT /v1/apps/{org}/{app}/source/chunks/{upload}", d.handleUploadChunk)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/source/chunks/{upload}/complete", d.handleCompleteSourceUpload)
	mux.HandleFunc("DELETE /v1/apps/{org}/{app}/source/chunks/{upload}", d.handleAbortSourceUpload)
	mux.HandleFunc("GET /v1/apps/{org}/{app}/env", d.handleAppEnv)
	mux.HandleFunc("PUT /v1/apps/{org}/{app}/env", d.handleUpdateAppEnv)
	mux.HandleFunc("DELETE /v1/apps/{org}/{app}/env", d.handleUpdateAppEnv)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/env/reveal", d.handleRevealAppEnv)
	mux.HandleFunc("PUT /v1/apps/{org}/{app}/visibility", d.handleSetVisibility)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/restore", d.handleSnapshotRestore)
	mux.HandleFunc("GET /v1/alerts", d.handleListAlerts)
	mux.HandleFunc("POST /v1/alerts", d.handlePutAlert)
	mux.HandleFunc("DELETE /v1/alerts", d.handleDeleteAlert)
	mux.HandleFunc("GET /v1/alert-channels", d.handleAlertChannelGet)
	mux.HandleFunc("PUT /v1/alert-channels", d.handleAlertChannelPut)
	mux.HandleFunc("DELETE /v1/alert-channels", d.handleAlertChannelDelete)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/shares", d.handleMintShare)
	mux.HandleFunc("DELETE /v1/apps/{org}/{app}/shares", d.handleRevokeShare)
	mux.HandleFunc("GET /v1/gate/{org}/{app}", d.handleGate)
	mux.HandleFunc("POST /v1/rollback", d.handleRollback)
	mux.HandleFunc("POST /v1/canary", d.handleCanary)
	mux.HandleFunc("POST /v1/canary/reconcile", d.handleCanaryReconcile)
	mux.HandleFunc("GET /v1/apps", d.handleListApps)
	mux.HandleFunc("DELETE /v1/apps", d.handleDeleteApp)
	mux.HandleFunc("GET /v1/status", d.handleStatus)
	mux.HandleFunc("GET /v1/logs", d.handleLogs)
	mux.HandleFunc("GET /v1/events", d.handleEvents)
	mux.HandleFunc("POST /v1/meter", d.handleMeter)
	mux.HandleFunc("POST /v1/org-quota", d.handleSetOrgQuota)
	mux.HandleFunc("GET /v1/org-quota", d.handleGetOrgQuota)
	mux.HandleFunc("POST /v1/prune", d.handlePrune)
	mux.HandleFunc("POST /v1/rollover", d.handleRollover)
	mux.HandleFunc("PUT /v1/bindings", d.handlePutBinding)
	mux.HandleFunc("GET /v1/bindings", d.handleListBindings)
	mux.HandleFunc("DELETE /v1/bindings", d.handleDeleteBinding)
	mux.HandleFunc("GET /v1/internal/deploy-spec", d.handleDeploySpec)
	mux.HandleFunc("POST /v1/internal/demote", d.handleInternalDemote)
	mux.HandleFunc("POST /v1/drill", d.handleDrill)
	mux.HandleFunc("GET /v1/cloud/link", d.handleGetCloudLink)
	mux.HandleFunc("POST /v1/cloud/link", d.handlePostCloudLink)
	mux.HandleFunc("DELETE /v1/cloud/link", d.handleDeleteCloudLink)
	mux.HandleFunc("PUT /v1/tokens", d.handlePutToken)
	mux.HandleFunc("GET /v1/tokens", d.handleListTokens)
	mux.HandleFunc("DELETE /v1/tokens", d.handleDeleteToken)
	mux.HandleFunc("POST /v1/nodes/register", d.handleNodeRegister)
	mux.HandleFunc("POST /v1/nodes/heartbeat", d.handleNodeHeartbeat)
	mux.HandleFunc("GET /v1/nodes", d.handleListNodes)
	mux.HandleFunc("GET /v1/nodes/select", d.handleSelectNode)
	mux.HandleFunc("DELETE /v1/nodes", d.handleDeleteNode)
	mux.HandleFunc("GET /v1/backup", d.handleBackup)
	mux.HandleFunc("GET /v1/export", d.handleExport)
	mux.HandleFunc("POST /v1/restore", d.handleRestore)
	mux.HandleFunc("POST /webhooks/github", d.handleGitHubWebhook)
	if h := d.mcpHandler.Load(); h != nil {
		for _, m := range []string{"GET", "POST", "DELETE"} {
			mux.Handle(m+" /mcp", *h)
		}
	}

	var handler http.Handler = mux
	handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPublicRoute(r.URL.Path) {
			mux.ServeHTTP(w, r)
			return
		}
		// Credential resolution (EXP-B): env token → admin; scoped token
		// record → scope in context + per-route authorize. No env token and
		// no minted tokens = local mode — the fail-closed bind (EXP-0)
		// already keeps such daemons on loopback.
		presented := presentedCredential(r)
		if token == "" && !d.hasUserTokens() {
			// The UI shell is static HTML — serve it regardless of a
			// stale/invalid bearer so browsers aren't locked out of a
			// public page; every /v1 fetch it makes still enforces auth.
			if r.Method == http.MethodGet && (r.URL.Path == "/" || r.URL.Path == "/ui") {
				mux.ServeHTTP(w, r)
				return
			}
			// Open local mode — credential-less requests stay open, but a
			// presented credential that resolves to a live token (e.g. a
			// CP relay token arriving over the tunnel) is still enforced.
			// Skipping the lookup would run every relayed task as admin.
			// A presented credential that resolves to nothing — revoked,
			// unknown, or garbage — is rejected, never silently upgraded
			// to admin: the tunnel reaches this handler with whatever
			// secret the CP last minted, including after revocation.
			if presented != "" {
				scope, err := d.LookupToken(presented)
				if err != nil || scope == nil {
					writeHTTPError(w, http.StatusUnauthorized, "unauthorized")
					return
				}
				if r.URL.Path != "/mcp" && !authorize(r, scope) {
					writeHTTPErrorCode(w, http.StatusForbidden, "FORBIDDEN", "token scope does not cover this resource")
					return
				}
				mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), scopeContextKey{}, scope)))
				return
			}
			mux.ServeHTTP(w, r)
			return
		}
		if token != "" && subtle.ConstantTimeCompare([]byte(presented), []byte(token)) == 1 {
			mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), scopeContextKey{}, &TokenScope{Admin: true})))
			return
		}
		if presented != "" {
			scope, err := d.LookupToken(presented)
			if err != nil {
				writeHTTPError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			if scope != nil {
				// /mcp is exempt from route-level authorize(): the JSON-RPC
				// body carries no org/app until tool-call time. Each tool
				// call re-presents this credential through the loopback
				// backend, so real per-route scope enforcement still applies
				// inside the handler.
				if r.URL.Path != "/mcp" && !authorize(r, scope) {
					writeHTTPErrorCode(w, http.StatusForbidden, "FORBIDDEN", "token scope does not cover this resource")
					return
				}
				mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), scopeContextKey{}, scope)))
				return
			}
		}
		// Basic challenge lets browsers log into / and /ui natively;
		// the cached credentials then also authorize the page's /v1
		// fetches. Prometheus can scrape /metrics via basic_auth.
		w.Header().Set("WWW-Authenticate", `Basic realm="smallcloud"`)
		writeHTTPError(w, http.StatusUnauthorized, "unauthorized")
	})

	handler = RejectFormContentTypeMiddleware(handler)
	trustedProxies := ParseTrustedProxies(os.Getenv("SMALLCLOUD_TRUSTED_PROXIES"))
	handler = RateLimitMiddlewareWithProxies(NewRateLimiter(rateLimitPerMinute(), time.Minute), trustedProxies, nil)(handler)
	handler = MaxInFlightMiddleware(maxInFlightRequests())(handler)
	handler = metrics.Middleware(handler)
	handler = SecurityHeadersMiddleware(handler)
	handler = RequestIDMiddleware(handler)
	return handler
}

// isPublicRoute reports routes reachable without credentials when
// SMALLCLOUD_API_TOKEN is set: liveness/readiness probes and the GitHub
// webhook, which authenticates via its own HMAC signature check.
func isPublicRoute(path string) bool {
	switch path {
	case "/healthz", "/readyz", "/webhooks/github":
		return true
	}
	// /v1/gate/* is the forward_auth target for private apps — it performs
	// the end-user share-token check itself, so it must be reachable
	// without daemon API credentials.
	return strings.HasPrefix(path, "/v1/gate/")
}

// presentedCredential returns the bearer token, or the HTTP Basic
// password (username ignored) — either may carry a scoped sc_* token.
func presentedCredential(r *http.Request) string {
	const prefix = "Bearer "
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, prefix) {
		return strings.TrimSpace(strings.TrimPrefix(auth, prefix))
	}
	if _, pw, ok := r.BasicAuth(); ok {
		return pw
	}
	return ""
}

// hasValidCredentials accepts either a Bearer token or HTTP Basic
// credentials whose password is the API token (username ignored).
func hasValidCredentials(r *http.Request, token string) bool {
	const prefix = "Bearer "
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, prefix) {
		return subtle.ConstantTimeCompare([]byte(auth[len(prefix):]), []byte(token)) == 1
	}
	if _, password, ok := r.BasicAuth(); ok {
		return subtle.ConstantTimeCompare([]byte(password), []byte(token)) == 1
	}
	return false
}

func maxInFlightRequests() int {
	const defaultMaxInFlight = 256
	raw := strings.TrimSpace(os.Getenv("SMALLCLOUD_MAX_INFLIGHT"))
	if raw == "" {
		return defaultMaxInFlight
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return defaultMaxInFlight
	}
	return v
}

func rateLimitPerMinute() int {
	const defaultRateLimit = 600
	raw := strings.TrimSpace(os.Getenv("SMALLCLOUD_RATE_LIMIT"))
	if raw == "" {
		return defaultRateLimit
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return defaultRateLimit
	}
	return v
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeHTTPError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB limit")
			return false
		}
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return false
	}
	if dec.More() || dec.Decode(&struct{}{}) != io.EOF {
		writeHTTPError(w, http.StatusBadRequest, "request body must contain a single JSON object")
		return false
	}
	return true
}

func writeHTTPJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeHTTPError(w http.ResponseWriter, status int, msg string) {
	writeHTTPJSON(w, status, map[string]string{"error": msg})
}

// writeHTTPErrorCode emits the typed error contract EXP-A builds on:
// {error: msg, code: CODE}. Existing callers keep the code-less shape.
func writeHTTPErrorCode(w http.ResponseWriter, status int, code, msg string) {
	writeHTTPJSON(w, status, map[string]string{"error": msg, "code": code})
}

func (d *Daemon) handleUploadSource(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("org")
	appName := r.PathValue("app")
	if err := validateTenantSlugs(orgID, appName); err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	sources := d.Sources()
	if sources == nil {
		writeHTTPErrorCode(w, http.StatusServiceUnavailable, "SOURCE_UNAVAILABLE", "daemon has no state dir bound")
		return
	}
	expectSHA := strings.TrimSpace(r.URL.Query().Get("sha256"))
	ref, buildDir, err := sources.StageUpload(orgID, appName, expectSHA, r.Body)
	if err != nil {
		switch {
		case errors.Is(err, ErrSourceTooLarge):
			writeHTTPErrorCode(w, http.StatusRequestEntityTooLarge, "SOURCE_TOO_LARGE", err.Error())
		case errors.Is(err, ErrSourceInvalid):
			writeHTTPErrorCode(w, http.StatusBadRequest, "SOURCE_INVALID", err.Error())
		case errors.Is(err, ErrSourceUploadBudget), errors.Is(err, ErrSourceNamespaceLimit):
			writeHTTPErrorCode(w, http.StatusTooManyRequests, "SOURCE_BUDGET", err.Error())
		default:
			writeHTTPError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	d.gcSourceNamespace(orgID, appName)
	writeHTTPJSON(w, http.StatusOK, map[string]string{
		"source_ref": ref,
		"build_dir":  buildDir,
	})
}

// gcSourceNamespace bounds the promoted source tree after an upload that
// may never reach a deploy — deployWithSourceNS GCs only on deploy, so
// repeated PUT /source calls would otherwise accumulate unbounded trees.
// keepRefs preserves the live release's tree.
func (d *Daemon) gcSourceNamespace(orgID, appName string) {
	sources := d.Sources()
	if sources == nil {
		return
	}
	d.metaMu.RLock()
	meta, ok := d.appMeta[tenantKey(orgID, appName)]
	d.metaMu.RUnlock()
	var keep []string
	if ok && meta.SourceRef != "" {
		keep = append(keep, meta.SourceRef)
	}
	// Live preview children share this namespace — keep their trees too.
	keep = append(keep, d.previewSourceRefs(orgID, appName)...)
	_ = sources.GC(orgID, appName, keep...)
}

// chunkSources resolves the source store for chunked-upload handlers.
func (d *Daemon) chunkSources(w http.ResponseWriter) *SourceStore {
	sources := d.Sources()
	if sources == nil {
		writeHTTPErrorCode(w, http.StatusServiceUnavailable, "SOURCE_UNAVAILABLE", "daemon has no state dir bound")
		return nil
	}
	return sources
}

func writeSourceErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrSourceTooLarge):
		writeHTTPErrorCode(w, http.StatusRequestEntityTooLarge, "SOURCE_TOO_LARGE", err.Error())
	case errors.Is(err, ErrSourceInvalid):
		writeHTTPErrorCode(w, http.StatusBadRequest, "SOURCE_INVALID", err.Error())
	case errors.Is(err, ErrSourceNotFound):
		writeHTTPErrorCode(w, http.StatusNotFound, "SOURCE_NOT_FOUND", err.Error())
	case errors.Is(err, ErrSourceUploadBudget):
		writeHTTPErrorCode(w, http.StatusTooManyRequests, "SOURCE_BUDGET", err.Error())
	case errors.Is(err, ErrSourceNamespaceLimit):
		writeHTTPErrorCode(w, http.StatusTooManyRequests, "SOURCE_BUDGET", err.Error())
	default:
		writeHTTPError(w, http.StatusInternalServerError, err.Error())
	}
}

// handleUploadChunk accepts one raw tar chunk of a chunked source upload
// (?index=N). Bodies stay under the relay task cap; the bundle cap is
// enforced across the session in SourceStore.
func (d *Daemon) handleUploadChunk(w http.ResponseWriter, r *http.Request) {
	orgID, appName, uploadID := r.PathValue("org"), r.PathValue("app"), r.PathValue("upload")
	index, err := strconv.Atoi(r.URL.Query().Get("index"))
	if err != nil || index < 0 {
		writeHTTPError(w, http.StatusBadRequest, "index query param must be a non-negative integer")
		return
	}
	sources := d.chunkSources(w)
	if sources == nil {
		return
	}
	if err := sources.PutChunk(orgID, appName, uploadID, index, io.LimitReader(r.Body, maxChunkBytes+1)); err != nil {
		writeSourceErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleCompleteSourceUpload promotes a chunked upload through the same
// tar validation and sha256 check as a single-shot PUT /source.
func (d *Daemon) handleCompleteSourceUpload(w http.ResponseWriter, r *http.Request) {
	orgID, appName, uploadID := r.PathValue("org"), r.PathValue("app"), r.PathValue("upload")
	sources := d.chunkSources(w)
	if sources == nil {
		return
	}
	expectSHA := strings.TrimSpace(r.URL.Query().Get("sha256"))
	ref, buildDir, err := sources.CompleteUpload(orgID, appName, uploadID, expectSHA)
	if err != nil {
		writeSourceErr(w, err)
		return
	}
	d.gcSourceNamespace(orgID, appName)
	writeHTTPJSON(w, http.StatusOK, map[string]string{
		"source_ref": ref,
		"build_dir":  buildDir,
	})
}

func (d *Daemon) handleAbortSourceUpload(w http.ResponseWriter, r *http.Request) {
	orgID, appName, uploadID := r.PathValue("org"), r.PathValue("app"), r.PathValue("upload")
	if sources := d.chunkSources(w); sources != nil {
		sources.AbortUpload(orgID, appName, uploadID)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *Daemon) handleDeploy(w http.ResponseWriter, r *http.Request) {
	var req deployRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	res, err := d.DeployWithSource(&req.Config, req.ReleaseID, req.SourceRef)
	if err != nil {
		switch {
		case errors.Is(err, ErrBudgetExceeded):
			writeHTTPErrorCode(w, http.StatusPaymentRequired, "BUDGET_EXCEEDED", err.Error())
		case errors.Is(err, ErrSourceInvalid):
			writeHTTPErrorCode(w, http.StatusBadRequest, "SOURCE_INVALID", err.Error())
		case errors.Is(err, ErrSourceNotFound):
			writeHTTPErrorCode(w, http.StatusNotFound, "SOURCE_NOT_FOUND", err.Error())
		case errors.Is(err, ErrReleaseExists):
			writeHTTPErrorCode(w, http.StatusConflict, "RELEASE_EXISTS", err.Error())
		case errors.Is(err, ErrDomainConflict):
			writeHTTPErrorCode(w, http.StatusConflict, "DOMAIN_CONFLICT", err.Error())
		case errors.Is(err, ErrDockerfileMissing):
			writeHTTPErrorCode(w, http.StatusUnprocessableEntity, "DOCKERFILE_MISSING", err.Error())
		case errors.Is(err, detect.ErrRuntimeUnsupported):
			writeHTTPErrorCode(w, http.StatusUnprocessableEntity, "RUNTIME_UNSUPPORTED", err.Error())
		case isValidationError(err):
			writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", err.Error())
		default:
			writeHTTPError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeHTTPJSON(w, http.StatusOK, res)
}

func (d *Daemon) handlePreviewDeploy(w http.ResponseWriter, r *http.Request) {
	var req PreviewRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	res, err := d.DeployPreview(req, time.Now().UTC())
	if err != nil {
		switch {
		case errors.Is(err, ErrPreviewLimit):
			writeHTTPErrorCode(w, http.StatusTooManyRequests, "PREVIEW_LIMIT", err.Error())
		case errors.Is(err, ErrNoRouteFound):
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		case errors.Is(err, ErrNestedPreview):
			writeHTTPErrorCode(w, http.StatusBadRequest, "NESTED_PREVIEW", err.Error())
		case errors.Is(err, ErrPreviewConflict):
			writeHTTPErrorCode(w, http.StatusConflict, "PREVIEW_CONFLICT", err.Error())
		case errors.Is(err, ErrBudgetExceeded):
			writeHTTPErrorCode(w, http.StatusPaymentRequired, "BUDGET_EXCEEDED", err.Error())
		case errors.Is(err, ErrDomainConflict):
			writeHTTPErrorCode(w, http.StatusConflict, "DOMAIN_CONFLICT", err.Error())
		case errors.Is(err, ErrDockerfileMissing):
			writeHTTPErrorCode(w, http.StatusUnprocessableEntity, "DOCKERFILE_MISSING", err.Error())
		case errors.Is(err, detect.ErrRuntimeUnsupported):
			writeHTTPErrorCode(w, http.StatusUnprocessableEntity, "RUNTIME_UNSUPPORTED", err.Error())
		case isValidationError(err):
			writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", err.Error())
		default:
			writeHTTPError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeHTTPJSON(w, http.StatusOK, res)
}

func (d *Daemon) handlePreviewDelete(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	orgID := q.Get("org_id")
	appName := queryAppParam(q)
	previewID := r.URL.Query().Get("preview_id")
	if orgID == "" || appName == "" || previewID == "" {
		writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", "org_id, app_name and preview_id are required")
		return
	}
	if err := d.DeletePreview(orgID, appName, previewID); err != nil {
		if errors.Is(err, ErrNoPreview) {
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
			return
		}
		writeHTTPError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (d *Daemon) handlePreviewList(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	orgID := q.Get("org_id")
	appName := queryAppParam(q)
	if orgID == "" || appName == "" {
		writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", "org_id and app_name are required")
		return
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{"previews": d.ListPreviews(orgID, appName)})
}

func (d *Daemon) handleRollback(w http.ResponseWriter, r *http.Request) {
	var req rollbackRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	route, err := d.Rollback(req.OrgID, req.AppName)
	if err != nil {
		switch {
		case errors.Is(err, ErrBudgetExceeded):
			writeHTTPErrorCode(w, http.StatusPaymentRequired, "BUDGET_EXCEEDED", err.Error())
		case errors.Is(err, ErrNoRouteFound):
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		case errors.Is(err, ErrNoStandbyRelease):
			writeHTTPErrorCode(w, http.StatusConflict, "NO_STANDBY_RELEASE", err.Error())
		default:
			writeHTTPError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	writeHTTPJSON(w, http.StatusOK, route)
}

func (d *Daemon) handleStatus(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	orgID := q.Get("org_id")
	appName := queryAppParam(q)
	if err := validateTenantSlugs(orgID, appName); err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}

	st, err := d.Status(orgID, appName)
	if err != nil {
		if errors.Is(err, ErrNoRouteFound) {
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
			return
		}
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, st)
}

func (d *Daemon) handleListApps(w http.ResponseWriter, r *http.Request) {
	apps := d.ListApps()
	// Scoped tokens see only their org (and app, when app-scoped).
	if scope := ScopeFromContext(r); scope != nil && !scope.Admin {
		filtered := apps[:0]
		for _, a := range apps {
			if a.OrgID != scope.OrgID {
				continue
			}
			if scope.AppName != "" && a.AppName != scope.AppName {
				continue
			}
			filtered = append(filtered, a)
		}
		apps = filtered
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"apps": apps,
	})
}

// Token management is admin-only by construction: scoped tokens get 403 in
// authorize() because /v1/tokens names no org. Local-mode callers (no
// credentials at all) pass through — same trust as every other local route.
func (d *Daemon) handlePutToken(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Label    string `json:"label"`
		OrgScope string `json:"org_scope"`
		AppScope string `json:"app_scope"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	// Scoped callers mint only inside their own scope: the org is forced
	// to the token's org and an app-scoped token can only re-mint its own
	// app — org_scope:"*" and foreign orgs are unreachable. An org-scoped
	// caller may narrow further via app_scope (validated by MintToken).
	if scope := ScopeFromContext(r); scope != nil && !scope.Admin {
		req.OrgScope = scope.OrgID
		if scope.AppName != "" {
			req.AppScope = scope.AppName
		}
	}
	rec, secret, err := d.MintToken(req.Label, req.OrgScope, req.AppScope)
	if err != nil {
		if isValidationError(err) || strings.Contains(err.Error(), "org_scope") || strings.Contains(err.Error(), "app_scope") {
			writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", err.Error())
		} else {
			writeHTTPError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{"token": secret, "record": rec})
}

func (d *Daemon) handleListTokens(w http.ResponseWriter, r *http.Request) {
	tokens := d.ListTokens()
	if scope := ScopeFromContext(r); scope != nil && !scope.Admin {
		// Scoped callers see only records inside their own scope — the
		// org_scope query param is ignored, never a filter they control.
		filtered := tokens[:0]
		for _, t := range tokens {
			if t.OrgScope != scope.OrgID {
				continue
			}
			if scope.AppName != "" && t.AppScope != scope.AppName {
				continue
			}
			filtered = append(filtered, t)
		}
		tokens = filtered
	} else if scope := r.URL.Query().Get("org_scope"); scope != "" {
		filtered := tokens[:0]
		for _, t := range tokens {
			if t.OrgScope == scope {
				filtered = append(filtered, t)
			}
		}
		tokens = filtered
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
}

func (d *Daemon) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := q.Get("id")
	if scope := ScopeFromContext(r); scope != nil && !scope.Admin {
		// Scoped revocation: the record must live inside the caller's
		// scope — an org_scope query param proves nothing.
		owned := false
		for _, t := range d.ListTokens() {
			if t.ID == id && t.OrgScope == scope.OrgID &&
				(scope.AppName == "" || t.AppScope == scope.AppName) {
				owned = true
				break
			}
		}
		if !owned {
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", "token not found for org")
			return
		}
	} else if scope := q.Get("org_scope"); scope != "" {
		// org_scope lets a relayed (non-admin) caller prove ownership: the
		// record must belong to that org or the revoke is refused.
		owned := false
		for _, t := range d.ListTokens() {
			if t.ID == id && t.OrgScope == scope {
				owned = true
				break
			}
		}
		if !owned {
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", "token not found for org")
			return
		}
	}
	if err := d.RevokeToken(id); err != nil {
		if errors.Is(err, ErrTokenNotFound) {
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		} else {
			writeHTTPError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{"revoked": id})
}

// handleSnapshotRestore rolls the app's SQLite file back to the latest
// verified litestream replica and restarts its containers. Explicit,
// audited — callers gate it behind a confirm step.
func (d *Daemon) handleSnapshotRestore(w http.ResponseWriter, r *http.Request) {
	orgID, appName := r.PathValue("org"), r.PathValue("app")
	if err := validateTenantSlugs(orgID, appName); err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	snap, err := d.RestoreSnapshot(r.Context(), orgID, appName)
	if err != nil {
		switch {
		case errors.Is(err, ErrNoRouteFound):
			writeHTTPError(w, http.StatusNotFound, err.Error())
		default:
			writeHTTPError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeHTTPJSON(w, http.StatusOK, snap)
}

// --- alert rules (Paper 14b) ------------------------------------------
// Org-scoped via ?org_id= (GET/DELETE) or body org_id (POST); scoped
// tokens are authorized by extractTargetOrgApp like every org surface.

func (d *Daemon) handleListAlerts(w http.ResponseWriter, r *http.Request) {
	orgID := r.URL.Query().Get("org_id")
	if orgID == "" {
		writeHTTPError(w, http.StatusBadRequest, "org_id required")
		return
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{"alerts": d.ListAlertRules(orgID)})
}

// alertsForOrg re-evaluates every app's budget state so List reports
// fresh firing flags even between mutations.
func (d *Daemon) alertsForOrg(orgID string) {
	for _, a := range d.ListApps() {
		if a.OrgID != orgID {
			continue
		}
		for _, ev := range d.alerts.Evaluate(orgID, a.AppName, a.Budget) {
			ev.Timestamp = time.Now().UTC()
			d.audit.Record(ev)
		}
	}
}

func (d *Daemon) handlePutAlert(w http.ResponseWriter, r *http.Request) {
	var req AlertRule
	if !decodeJSONBody(w, r, &req) {
		return
	}
	saved, err := d.PutAlertRule(&req)
	if err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, saved)
}

// resolvedScopeDenied re-checks a caller's token scope against the
// resource a handler actually resolved — authorize() only sees the
// request's declared targets, so ID/repo-keyed deletes must prove the
// resolved record belongs to the token's app before mutating it.
func resolvedScopeDenied(r *http.Request, orgID, appName string) bool {
	scope := ScopeFromContext(r)
	if scope == nil || scope.Admin {
		return false
	}
	if scope.OrgID != "" && orgID != scope.OrgID {
		return true
	}
	if scope.AppName != "" && appName != scope.AppName {
		return true
	}
	return false
}

func (d *Daemon) handleDeleteAlert(w http.ResponseWriter, r *http.Request) {
	orgID := r.URL.Query().Get("org_id")
	id := r.URL.Query().Get("id")
	if orgID == "" || id == "" {
		writeHTTPError(w, http.StatusBadRequest, "org_id and id required")
		return
	}
	if rule := d.alerts.RuleByID(orgID, id); rule != nil && resolvedScopeDenied(r, rule.OrgID, rule.AppName) {
		writeHTTPErrorCode(w, http.StatusForbidden, "FORBIDDEN", "token scope does not cover this resource")
		return
	}
	if err := d.DeleteAlertRule(orgID, id); err != nil {
		writeHTTPError(w, http.StatusNotFound, err.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (d *Daemon) handleDeleteApp(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	orgID := q.Get("org_id")
	appName := queryAppParam(q)
	if err := validateTenantSlugs(orgID, appName); err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := d.DeleteApp(orgID, appName); err != nil {
		if errors.Is(err, ErrNoRouteFound) {
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
			return
		}
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"deleted":  true,
		"org_id":   orgID,
		"app_name": appName,
	})
}

func (d *Daemon) handleEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	orgID := q.Get("org_id")
	appName := queryAppParam(q)
	eventType := strings.TrimSpace(r.URL.Query().Get("type"))
	limit := 0
	if rawLimit := q.Get("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil {
			writeHTTPError(w, http.StatusBadRequest, "limit must be an integer")
			return
		}
		limit = parsed
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"events": d.Audit().ListFiltered(orgID, appName, eventType, limit),
	})
}

func (d *Daemon) handleMeter(w http.ResponseWriter, r *http.Request) {
	var req meterRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if err := validateTenantSlugs(req.OrgID, req.AppName); err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}

	var st AppBudgetState
	var err error
	if req.MaxMonthlyUSD > 0 {
		st, err = d.SetMaxBudget(req.OrgID, req.AppName, req.MaxMonthlyUSD)
		if err != nil {
			writeHTTPError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	if req.DeltaUSD != 0 || req.MaxMonthlyUSD == 0 {
		if req.DeltaUSD > 1000 || req.DeltaUSD < -1000 {
			writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", "delta_usd manual adjustments are bounded to ±1000")
			return
		}
		if req.DeltaUSD < 0 {
			// BudgetTracker.RecordSpend only accepts positive deltas —
			// downward adjustments are not supported yet.
			writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", "delta_usd must be non-negative; downward adjustments are not supported")
			return
		}
		if req.DeltaUSD != 0 {
			d.audit.Record(AuditEvent{
				Type:    "meter_manual",
				OrgID:   req.OrgID,
				AppName: req.AppName,
				Detail:  fmt.Sprintf("delta_usd=%.4f", req.DeltaUSD),
			})
		}
		st, err = d.RecordSpend(req.OrgID, req.AppName, req.DeltaUSD)
		if err != nil {
			if errors.Is(err, ErrBudgetExceeded) {
				writeHTTPJSON(w, http.StatusPaymentRequired, st)
				return
			}
			writeHTTPError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	writeHTTPJSON(w, http.StatusOK, st)
}

func (d *Daemon) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeHTTPJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (d *Daemon) handleReadyz(w http.ResponseWriter, r *http.Request) {
	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"ready": true,
		"apps":  len(d.ListApps()),
		"nodes": len(d.WorkerPool().ListNodes()),
	})
}

func escapePromLabel(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

func (d *Daemon) writeMetrics(w http.ResponseWriter, metrics *HTTPMetrics, startedAt time.Time, orgFilter string) {
	apps := d.ListApps()
	if orgFilter != "" {
		filtered := apps[:0]
		for _, app := range apps {
			if app.OrgID == orgFilter {
				filtered = append(filtered, app)
			}
		}
		apps = filtered
	}
	nodes := d.WorkerPool().ListNodes()
	healthyNodes := 0
	for _, node := range nodes {
		if node.Healthy {
			healthyNodes++
		}
	}

	var requestsTotal uint64
	var errorsTotal uint64
	var budgetExceededTotal uint64
	if metrics != nil {
		requestsTotal = metrics.RequestsTotal.Load()
		errorsTotal = metrics.ErrorsTotal.Load()
		budgetExceededTotal = metrics.BudgetExceededTotal.Load()
	}

	uptimeSeconds := 0.0
	if !startedAt.IsZero() {
		uptimeSeconds = time.Since(startedAt).Seconds()
		if uptimeSeconds < 0 {
			uptimeSeconds = 0
		}
	}

	var buf bytes.Buffer

	fmt.Fprintf(&buf, "# TYPE smallcloud_apps_total gauge\n")
	fmt.Fprintf(&buf, "smallcloud_apps_total %d\n", len(apps))

	fmt.Fprintf(&buf, "# TYPE smallcloud_app_budget_limit_usd gauge\n")
	for _, app := range apps {
		org := escapePromLabel(app.OrgID)
		name := escapePromLabel(app.AppName)
		fmt.Fprintf(&buf, "smallcloud_app_budget_limit_usd{org_id=\"%s\",app=\"%s\"} %s\n", org, name, strconv.FormatFloat(app.Budget.MaxMonthlyUSD, 'f', -1, 64))
	}

	fmt.Fprintf(&buf, "# TYPE smallcloud_app_budget_spend_usd gauge\n")
	for _, app := range apps {
		org := escapePromLabel(app.OrgID)
		name := escapePromLabel(app.AppName)
		fmt.Fprintf(&buf, "smallcloud_app_budget_spend_usd{org_id=\"%s\",app=\"%s\"} %s\n", org, name, strconv.FormatFloat(app.Budget.CurrentUSD, 'f', -1, 64))
	}

	fmt.Fprintf(&buf, "# TYPE smallcloud_app_halted gauge\n")
	for _, app := range apps {
		org := escapePromLabel(app.OrgID)
		name := escapePromLabel(app.AppName)
		halted := 0
		if app.Budget.Halted {
			halted = 1
		}
		fmt.Fprintf(&buf, "smallcloud_app_halted{org_id=\"%s\",app=\"%s\"} %d\n", org, name, halted)
	}

	fmt.Fprintf(&buf, "# TYPE smallcloud_app_last_drill_rpo_bound_ms gauge\n")
	for _, app := range apps {
		if app.LastDrill == nil || app.LastDrill.RPOBoundMs < 0 {
			continue
		}
		org := escapePromLabel(app.OrgID)
		name := escapePromLabel(app.AppName)
		fmt.Fprintf(&buf, "smallcloud_app_last_drill_rpo_bound_ms{org_id=\"%s\",app=\"%s\"} %d\n",
			org, name, app.LastDrill.RPOBoundMs)
	}

	fmt.Fprintf(&buf, "# TYPE smallcloud_http_requests_total counter\n")
	fmt.Fprintf(&buf, "smallcloud_http_requests_total %d\n", requestsTotal)

	fmt.Fprintf(&buf, "# TYPE smallcloud_http_errors_total counter\n")
	fmt.Fprintf(&buf, "smallcloud_http_errors_total %d\n", errorsTotal)

	fmt.Fprintf(&buf, "# TYPE smallcloud_budget_exceeded_total counter\n")
	fmt.Fprintf(&buf, "smallcloud_budget_exceeded_total %d\n", budgetExceededTotal)

	fmt.Fprintf(&buf, "# TYPE smallcloud_exports_total counter\n")
	fmt.Fprintf(&buf, "smallcloud_exports_total %d\n", d.exportCount.Load())

	fmt.Fprintf(&buf, "# TYPE smallcloud_drills_total counter\n")
	fmt.Fprintf(&buf, "smallcloud_drills_total %d\n", d.drillCount.Load())

	fmt.Fprintf(&buf, "# TYPE smallcloud_drill_failures_total counter\n")
	fmt.Fprintf(&buf, "smallcloud_drill_failures_total %d\n", d.drillFailCount.Load())

	if m := d.appMinter(); m != nil {
		mints, hits := m.Stats()
		fmt.Fprintf(&buf, "# TYPE smallcloud_githubapp_token_mints_total counter\n")
		fmt.Fprintf(&buf, "smallcloud_githubapp_token_mints_total %d\n", mints)
		fmt.Fprintf(&buf, "# TYPE smallcloud_githubapp_token_cache_hits_total counter\n")
		fmt.Fprintf(&buf, "smallcloud_githubapp_token_cache_hits_total %d\n", hits)
	}

	fmt.Fprintf(&buf, "# TYPE smallcloud_daemon_uptime_seconds gauge\n")
	fmt.Fprintf(&buf, "smallcloud_daemon_uptime_seconds %s\n", strconv.FormatFloat(uptimeSeconds, 'f', -1, 64))

	fmt.Fprintf(&buf, "# TYPE smallcloud_worker_nodes_total gauge\n")
	fmt.Fprintf(&buf, "smallcloud_worker_nodes_total %d\n", len(nodes))

	fmt.Fprintf(&buf, "# TYPE smallcloud_worker_nodes_healthy gauge\n")
	fmt.Fprintf(&buf, "smallcloud_worker_nodes_healthy %d\n", healthyNodes)

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (d *Daemon) handleRollover(w http.ResponseWriter, r *http.Request) {
	ts := time.Now().UTC()
	force := false
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				writeHTTPError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB limit")
				return
			}
			writeHTTPError(w, http.StatusBadRequest, err.Error())
			return
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			var req rolloverRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				writeHTTPError(w, http.StatusBadRequest, err.Error())
				return
			}
			if !req.Timestamp.IsZero() {
				ts = req.Timestamp.UTC()
			}
			force = req.Force
		}
	}

	// Rollover authority (F4): a caller timestamp can no longer reset the
	// spend period at will — any target month that differs from the
	// server's current month (past OR future) needs force + an audit
	// trail, or a stale timestamp would zero CurrentUSD and clear
	// Halted without force.
	targetMonth := ts.UTC().Format("2006-01")
	currentMonth := time.Now().UTC().Format("2006-01")
	if targetMonth != currentMonth {
		if !force {
			writeHTTPErrorCode(w, http.StatusConflict, "ROLLOVER_PREMATURE",
				fmt.Sprintf("target month %s differs from the current month %s; pass force to override", targetMonth, currentMonth))
			return
		}
		d.audit.Record(AuditEvent{
			Type:   "rollover_forced",
			Detail: fmt.Sprintf("target=%s", targetMonth),
		})
	}

	count := d.RolloverAll(ts)
	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"rolled_over": count,
		"month":       ts.UTC().Format("2006-01"),
	})
}

func (d *Daemon) handleCanary(w http.ResponseWriter, r *http.Request) {
	var req canaryRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	route, err := d.SetCanaryWeight(req.OrgID, req.AppName, req.CanaryWeight)
	if err != nil {
		if errors.Is(err, ErrNoRouteFound) {
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
			return
		}
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, route)
}

func (d *Daemon) handleCanaryReconcile(w http.ResponseWriter, r *http.Request) {
	var req canaryReconcileRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	if err := validateTenantSlugs(req.OrgID, req.AppName); err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}

	healthPath := strings.TrimSpace(req.HealthPath)
	if healthPath == "" {
		d.metaMu.RLock()
		meta, ok := d.appMeta[tenantKey(req.OrgID, req.AppName)]
		d.metaMu.RUnlock()
		if ok && strings.TrimSpace(meta.Healthcheck) != "" {
			healthPath = strings.TrimSpace(meta.Healthcheck)
		} else {
			healthPath = "/healthz"
		}
	}

	timeoutMs := req.TimeoutMs
	if timeoutMs <= 0 {
		timeoutMs = 2000
	}
	if timeoutMs > 30000 {
		timeoutMs = 30000
	}

	decision, err := EvaluateAndReconcileCanary(
		r.Context(),
		d,
		req.OrgID,
		req.AppName,
		healthPath,
		25*time.Millisecond,
		time.Duration(timeoutMs)*time.Millisecond,
	)
	if err != nil {
		if errors.Is(err, ErrNoRouteFound) {
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
			return
		}
		writeHTTPError(w, http.StatusInternalServerError, err.Error())
		return
	}
	d.persistNow()

	writeHTTPJSON(w, http.StatusOK, decision)
}

func (d *Daemon) handleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	orgID := q.Get("org_id")
	appName := queryAppParam(q)
	if err := validateTenantSlugs(orgID, appName); err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}

	tail := 0
	if rawTail := q.Get("tail"); rawTail != "" {
		parsed, err := strconv.Atoi(rawTail)
		if err != nil || parsed < 0 {
			writeHTTPError(w, http.StatusBadRequest, "tail must be a non-negative integer")
			return
		}
		tail = parsed
	}

	releaseID := q.Get("release_id")
	if releaseID == "" {
		route, ok := d.router.GetRoute(orgID, appName)
		if !ok || route.ActiveReleaseID == "" {
			writeHTTPError(w, http.StatusNotFound, fmt.Sprintf("%s for %s/%s", ErrNoRouteFound.Error(), orgID, appName))
			return
		}
		releaseID = route.ActiveReleaseID
	}

	logs, err := d.AppLogs(r.Context(), orgID, appName, releaseID, tail)
	if err != nil {
		if errors.Is(err, ErrNoRouteFound) {
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
			return
		}
		writeHTTPError(w, http.StatusBadGateway, err.Error())
		return
	}

	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"org_id":     orgID,
		"app_name":   appName,
		"release_id": releaseID,
		"logs":       logs,
	})
}

func (d *Daemon) handleSetOrgQuota(w http.ResponseWriter, r *http.Request) {
	var req orgQuotaRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if !config.IsValidSlug(req.OrgID) {
		writeHTTPError(w, http.StatusBadRequest, "org_id must be a valid lowercase alphanumeric slug")
		return
	}

	summary, err := d.SetOrgQuota(req.OrgID, req.MaxMonthlyUSD)
	if err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, summary)
}

func (d *Daemon) handleGetOrgQuota(w http.ResponseWriter, r *http.Request) {
	orgID := r.URL.Query().Get("org_id")
	summary, err := d.OrgSummary(orgID)
	if err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, summary)
}

func (d *Daemon) handlePrune(w http.ResponseWriter, r *http.Request) {
	var req pruneRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	pruned, err := d.Storage().PruneSnapshots(req.OrgID, req.AppName, req.KeepLast)
	if err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	d.persistNow()
	writeHTTPJSON(w, http.StatusOK, map[string]int{
		"pruned": pruned,
	})
}

func (d *Daemon) handleNodeRegister(w http.ResponseWriter, r *http.Request) {
	var node WorkerNode
	if !decodeJSONBody(w, r, &node) {
		return
	}

	registered, err := d.WorkerPool().RegisterNode(node)
	if err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	d.persistNow()
	writeHTTPJSON(w, http.StatusOK, registered)
}

func (d *Daemon) handleNodeHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req nodeHeartbeatRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}

	node, err := d.WorkerPool().Heartbeat(req.ID, req.ActiveApps)
	if err != nil {
		if errors.Is(err, ErrNodeNotFound) {
			writeHTTPError(w, http.StatusNotFound, err.Error())
			return
		}
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, node)
}

func (d *Daemon) handleListNodes(w http.ResponseWriter, r *http.Request) {
	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"nodes": d.WorkerPool().ListNodes(),
	})
}

func (d *Daemon) handleSelectNode(w http.ResponseWriter, r *http.Request) {
	region := strings.TrimSpace(r.URL.Query().Get("region"))
	node, err := d.WorkerPool().SelectNode(region)
	if err != nil {
		if errors.Is(err, ErrNoHealthyNode) {
			writeHTTPError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		writeHTTPError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeHTTPJSON(w, http.StatusOK, node)
}

func (d *Daemon) handleDeleteNode(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeHTTPError(w, http.StatusBadRequest, "worker node id is required")
		return
	}
	if !d.WorkerPool().RemoveNode(id) {
		writeHTTPError(w, http.StatusNotFound, fmt.Sprintf("%s: %s", ErrNodeNotFound.Error(), id))
		return
	}
	d.Audit().Record(AuditEvent{
		Type:   "node_removed",
		Detail: fmt.Sprintf("id=%s", id),
	})
	d.persistNow()
	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"deleted": true,
		"id":      id,
	})
}

func (d *Daemon) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	secret := os.Getenv("SMALLCLOUD_GITHUB_WEBHOOK_SECRET")
	if secret == "" {
		writeHTTPError(w, http.StatusServiceUnavailable, "github webhook secret is not configured")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeHTTPError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB limit")
			return
		}
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := VerifyGitHubSignature(secret, body, r.Header.Get("X-Hub-Signature-256")); err != nil {
		writeHTTPError(w, http.StatusUnauthorized, err.Error())
		return
	}

	delivery := r.Header.Get("X-GitHub-Delivery")
	eventType := r.Header.Get("X-GitHub-Event")
	if eventType == "" {
		eventType = "push" // legacy callers without the event header
	}

	switch eventType {
	case "push":
		ev, err := ParseGitHubPushEvent(body)
		if err != nil {
			writeHTTPError(w, http.StatusBadRequest, err.Error())
			return
		}
		orgID := ""
		appName := ev.Repository
		if parts := strings.SplitN(ev.Repository, "/", 2); len(parts) == 2 {
			orgID = parts[0]
			appName = parts[1]
		}
		d.Audit().Record(AuditEvent{
			Type:      "gitops_push",
			OrgID:     orgID,
			AppName:   appName,
			ReleaseID: ev.CommitSHA,
			Detail:    fmt.Sprintf("repo=%s branch=%s commit=%s pusher=%s", ev.Repository, ev.Branch, ev.CommitSHA, ev.Pusher),
		})
		out := d.handlePush(ev, delivery, repoDefaultBranch(body))
		writeHTTPJSON(w, http.StatusAccepted, out)
	case "pull_request":
		ev, err := parseGitHubPREvent(body)
		if err != nil {
			writeHTTPError(w, http.StatusBadRequest, err.Error())
			return
		}
		out := d.handlePREvent(ev, delivery)
		writeHTTPJSON(w, http.StatusAccepted, out)
	case "installation", "installation_repositories":
		inst, repos, action, ok := parseGitHubInstallationEvent(eventType, body)
		if !ok {
			writeHTTPJSON(w, http.StatusAccepted, webhookOutcome{Deploy: false, Reason: "event_ignored"})
			return
		}
		switch action {
		case "deleted":
			d.upsertInstallation(inst, nil, true)
		case "repos_added", "repos_removed":
			d.mergeInstallationRepos(inst, repos, action == "repos_added")
		default:
			d.upsertInstallation(inst, repos, false)
		}
		d.Audit().Record(AuditEvent{
			Type:   "github_app_install",
			Detail: fmt.Sprintf("installation=%d account=%s action=%s", inst.ID, inst.AccountLogin, action),
		})
		writeHTTPJSON(w, http.StatusAccepted, webhookOutcome{Deploy: false, Reason: "installation_" + action})
	default:
		writeHTTPJSON(w, http.StatusAccepted, webhookOutcome{Deploy: false, Reason: "event_ignored"})
	}
}

func (d *Daemon) handlePutBinding(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Repo    string `json:"repo"`
		OrgID   string `json:"org_id"`
		AppName string `json:"app_name"`
		Branch  string `json:"branch"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	b, err := d.AddBinding(req.Repo, req.OrgID, req.AppName, req.Branch)
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidRepo):
			writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", err.Error())
		case errors.Is(err, ErrBindingExists):
			writeHTTPErrorCode(w, http.StatusConflict, "BINDING_EXISTS", err.Error())
		case isValidationError(err):
			writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", err.Error())
		default:
			writeHTTPError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeHTTPJSON(w, http.StatusOK, b)
}

func (d *Daemon) handleListBindings(w http.ResponseWriter, r *http.Request) {
	bindings := d.ListBindings()
	if orgID := strings.TrimSpace(r.URL.Query().Get("org_id")); orgID != "" {
		filtered := bindings[:0]
		for _, b := range bindings {
			if b.OrgID == orgID {
				filtered = append(filtered, b)
			}
		}
		bindings = filtered
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{"bindings": bindings})
}

func (d *Daemon) handleDrill(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OrgID   string `json:"org_id"`
		AppName string `json:"app_name"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	receipt, err := d.Drill(r.Context(), req.OrgID, req.AppName)
	if err != nil {
		switch {
		case errors.Is(err, ErrNoReplica):
			writeHTTPErrorCode(w, http.StatusConflict, "NO_REPLICA", err.Error())
		case errors.Is(err, ErrNoRouteFound):
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		case isValidationError(err):
			writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", err.Error())
		default:
			writeHTTPError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeHTTPJSON(w, http.StatusOK, receipt)
}

func (d *Daemon) handleDeleteBinding(w http.ResponseWriter, r *http.Request) {
	repo := r.URL.Query().Get("repo")
	orgID := strings.TrimSpace(r.URL.Query().Get("org_id"))
	// The binding resolves by repo, not by the caller's declared app —
	// prove the resolved binding belongs to the token's scope before
	// deleting, or an app-scoped token could unlink another app's repo.
	if b, ok := d.bindingFor(repo); ok && resolvedScopeDenied(r, b.OrgID, b.AppName) {
		writeHTTPErrorCode(w, http.StatusForbidden, "FORBIDDEN", "token scope does not cover this resource")
		return
	}
	var err error
	if orgID != "" {
		err = d.RemoveBindingForOrg(repo, orgID)
	} else {
		err = d.RemoveBinding(repo)
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidRepo):
			writeHTTPErrorCode(w, http.StatusBadRequest, "VALIDATION", err.Error())
		case errors.Is(err, ErrBindingMissing):
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
		default:
			writeHTTPError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{"deleted": repo})
}

func (d *Daemon) handleBackup(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	orgID := q.Get("org_id")
	appName := queryAppParam(q)
	if err := validateTenantSlugs(orgID, appName); err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}

	tmpFile, err := os.CreateTemp(os.TempDir(), "smallcloud-backup-*.tar.gz")
	if err != nil {
		writeHTTPError(w, http.StatusInternalServerError, err.Error())
		return
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpPath)

	if _, err := ExportBackupBundle(d, orgID, appName, tmpPath); err != nil {
		if errors.Is(err, ErrNoRouteFound) {
			writeHTTPErrorCode(w, http.StatusNotFound, "NOT_FOUND", err.Error())
			return
		}
		writeHTTPError(w, http.StatusInternalServerError, err.Error())
		return
	}

	f, err := os.Open(tmpPath)
	if err != nil {
		writeHTTPError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s-backup.tar.gz"`, orgID, appName))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

// handleExport streams the org export bundle (audit + snapshots +
// configs + bindings) — the offboarding path (MOAT-SWITCH-03).
func (d *Daemon) handleExport(w http.ResponseWriter, r *http.Request) {
	orgID := r.URL.Query().Get("org_id")
	if orgID == "" {
		orgID = r.URL.Query().Get("org")
	}
	if !config.IsValidSlug(orgID) {
		writeHTTPError(w, http.StatusBadRequest, "valid org_id required")
		return
	}

	tmpFile, err := os.CreateTemp(os.TempDir(), "smallcloud-export-*.tar.gz")
	if err != nil {
		writeHTTPError(w, http.StatusInternalServerError, err.Error())
		return
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(tmpPath)

	if _, err := ExportOrgBundle(d, orgID, tmpPath); err != nil {
		writeHTTPError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// Hosted path (ADR-015): when the CP relays this request it attaches
	// a single-use upload token — stream the bundle straight to the CP
	// instead of returning it through the size-capped tunnel. The task
	// result is then a small JSON receipt.
	if token := strings.TrimSpace(r.Header.Get(cloudExportUploadHeader)); token != "" {
		n, err := d.uploadExportBundle(r.Context(), tmpPath, token)
		if err != nil {
			writeHTTPError(w, http.StatusBadGateway, "export upload failed: "+err.Error())
			return
		}
		writeHTTPJSON(w, http.StatusOK, map[string]any{
			"uploaded": true, "bytes": n, "org_id": orgID,
		})
		return
	}

	f, err := os.Open(tmpPath)
	if err != nil {
		writeHTTPError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-export.tar.gz"`, orgID))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

func (d *Daemon) handleRestore(w http.ResponseWriter, r *http.Request) {
	const maxRestoreBodyBytes = 64 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxRestoreBodyBytes)

	tmpFile, err := os.CreateTemp(os.TempDir(), "smallcloud-restore-*.tar.gz")
	if err != nil {
		writeHTTPError(w, http.StatusInternalServerError, err.Error())
		return
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if _, err := io.Copy(tmpFile, r.Body); err != nil {
		_ = tmpFile.Close()
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			writeHTTPError(w, http.StatusRequestEntityTooLarge, "request body exceeds 64 MiB limit")
			return
		}
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := tmpFile.Close(); err != nil {
		writeHTTPError(w, http.StatusInternalServerError, err.Error())
		return
	}

	manifest, err := RestoreBackupBundle(d, tmpPath)
	if err != nil {
		writeHTTPError(w, http.StatusBadRequest, err.Error())
		return
	}

	writeHTTPJSON(w, http.StatusOK, manifest)
}

func isValidationError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return len(msg) >= 15 && msg[:15] == "validate config"
}
