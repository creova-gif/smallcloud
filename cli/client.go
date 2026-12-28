package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/creova-gif/smallcloud/agent"
	"github.com/creova-gif/smallcloud/daemon"
	"github.com/creova-gif/smallcloud/pkg/config"
)

const defaultClientTimeout = 5 * time.Second

// handlerTransport serves HTTP requests through an http.Handler in
// process — the /mcp endpoint's backend calls the daemon's own routes so
// the caller's credential re-resolves through the normal middleware
// (same pattern the CP tunnel's executeTask uses).
type handlerTransport struct {
	h http.Handler
}

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	// In-process requests carry no RemoteAddr — without a per-credential
	// key the rate limiter buckets every MCP caller into one shared ""
	// bucket. Derive a stable synthetic IP per credential, same pattern
	// as the CP tunnel's executeTask.
	if r.RemoteAddr == "" {
		sum := sha256.Sum256([]byte(mcpCredential(r)))
		r.RemoteAddr = fmt.Sprintf("10.%d.%d.%d:0", sum[0], sum[1], sum[2])
	}
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

// mcpCredential mirrors daemon's presentedCredential: Bearer token, or
// Basic password.
func mcpCredential(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	if _, pw, ok := r.BasicAuth(); ok {
		return pw
	}
	return ""
}

// newMCPHandler builds the streamable-HTTP MCP endpoint (EXP-A's deferred
// remote transport — the daemon now has a TLS mechanism). Each tool call
// re-presents the caller's credential through the daemon's own handler,
// so scope enforcement is identical to direct /v1 access.
func newMCPHandler(d *daemon.Daemon, token string) http.Handler {
	inner := d.HandlerWithAuth(token)
	return agent.NewStreamableHandler(func(r *http.Request) agent.Backend {
		c := NewDaemonClient("http://daemon.local", mcpCredential(r))
		c.HTTP = &http.Client{Transport: handlerTransport{inner}}
		return c
	})
}

type DaemonClient struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

func NewDaemonClient(baseURL, token string) *DaemonClient {
	return &DaemonClient{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		Token:   token,
		HTTP:    &http.Client{Timeout: defaultClientTimeout},
	}
}

func (c *DaemonClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: defaultClientTimeout}
}

func (c *DaemonClient) doJSON(ctx context.Context, method, path string, reqBody, respBody any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal %s %s request: %w", method, path, err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	contentType := ""
	if reqBody != nil {
		contentType = "application/json"
	}
	return c.doRaw(ctx, method, path, contentType, bodyReader, respBody)
}

// doRaw sends an arbitrary request body (used by the tar source upload) with
// the same auth and error-decoding behavior as doJSON.
func (c *DaemonClient) doRaw(ctx context.Context, method, path, contentType string, body io.Reader, respBody any) error {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return errors.New("daemon base URL is empty")
	}

	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return fmt.Errorf("build %s %s request: %w", method, path, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("read %s %s response: %w", method, path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errPayload struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rawResp, &errPayload)
		msg := strings.TrimSpace(errPayload.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(rawResp))
		}
		if resp.StatusCode == http.StatusPaymentRequired {
			if msg != "" {
				return fmt.Errorf("%w: %s", daemon.ErrBudgetExceeded, msg)
			}
			return fmt.Errorf("%w (status %d)", daemon.ErrBudgetExceeded, resp.StatusCode)
		}
		if msg != "" {
			return fmt.Errorf("daemon %s %s failed (status %d): %s", method, path, resp.StatusCode, msg)
		}
		return fmt.Errorf("daemon %s %s failed (status %d)", method, path, resp.StatusCode)
	}

	if respBody != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, respBody); err != nil {
			return fmt.Errorf("decode %s %s response: %w", method, path, err)
		}
	}
	return nil
}

func (c *DaemonClient) UploadSource(ctx context.Context, orgID, appName, sha256Hex string, tar io.Reader) (sourceRef, buildDir string, err error) {
	path := fmt.Sprintf("/v1/apps/%s/%s/source", orgID, appName)
	if sha256Hex != "" {
		path += "?sha256=" + sha256Hex
	}
	var out struct {
		SourceRef string `json:"source_ref"`
		BuildDir  string `json:"build_dir"`
	}
	if err := c.doRaw(ctx, http.MethodPut, path, "application/x-tar", tar, &out); err != nil {
		return "", "", err
	}
	return out.SourceRef, out.BuildDir, nil
}

func (c *DaemonClient) Deploy(ctx context.Context, cfg *config.Config, releaseID string) (*daemon.DeploymentResult, error) {
	return c.DeployWithSource(ctx, cfg, releaseID, "")
}

// DeployWithSource deploys with a source_ref produced by UploadSource —
// the daemon builds the promoted tree instead of its own cwd.
func (c *DaemonClient) DeployWithSource(ctx context.Context, cfg *config.Config, releaseID, sourceRef string) (*daemon.DeploymentResult, error) {
	if cfg == nil {
		return nil, errors.New("deploy config is nil")
	}
	req := struct {
		Config    config.Config `json:"config"`
		ReleaseID string        `json:"release_id"`
		SourceRef string        `json:"source_ref,omitempty"`
	}{
		Config:    *cfg,
		ReleaseID: releaseID,
		SourceRef: sourceRef,
	}
	var out daemon.DeploymentResult
	if err := c.doJSON(ctx, http.MethodPost, "/v1/deploy", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *DaemonClient) DeployPreview(ctx context.Context, req daemon.PreviewRequest) (*daemon.PreviewResult, error) {
	var out daemon.PreviewResult
	if err := c.doJSON(ctx, http.MethodPost, "/v1/preview", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *DaemonClient) DeletePreview(ctx context.Context, orgID, appName, previewID string) error {
	q := url.Values{}
	q.Set("org_id", orgID)
	q.Set("app_name", appName)
	q.Set("preview_id", previewID)
	return c.doJSON(ctx, http.MethodDelete, "/v1/preview?"+q.Encode(), nil, nil)
}

func (c *DaemonClient) ListPreviews(ctx context.Context, orgID, appName string) ([]daemon.PreviewResult, error) {
	q := url.Values{}
	q.Set("org_id", orgID)
	q.Set("app_name", appName)
	var out struct {
		Previews []daemon.PreviewResult `json:"previews"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/previews?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return out.Previews, nil
}

func (c *DaemonClient) MintToken(ctx context.Context, label, orgScope, appScope string) (string, *daemon.TokenRecord, error) {
	var out struct {
		Token  string             `json:"token"`
		Record daemon.TokenRecord `json:"record"`
	}
	body := map[string]string{"label": label, "org_scope": orgScope, "app_scope": appScope}
	if err := c.doJSON(ctx, http.MethodPut, "/v1/tokens", body, &out); err != nil {
		return "", nil, err
	}
	return out.Token, &out.Record, nil
}

func (c *DaemonClient) RevokeToken(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, "/v1/tokens?id="+url.QueryEscape(id), nil, nil)
}

func (c *DaemonClient) ListTokens(ctx context.Context) ([]daemon.TokenRecord, error) {
	var out struct {
		Tokens []daemon.TokenRecord `json:"tokens"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/tokens", nil, &out); err != nil {
		return nil, err
	}
	return out.Tokens, nil
}

func (c *DaemonClient) Drill(ctx context.Context, orgID, appName string) (*daemon.DrillReceipt, error) {
	var out daemon.DrillReceipt
	body := map[string]string{"org_id": orgID, "app_name": appName}
	if err := c.doJSON(ctx, http.MethodPost, "/v1/drill", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RestoreSnapshot rolls the app's SQLite file back to the latest verified
// replica and restarts its containers (POST /v1/apps/{org}/{app}/restore).
func (c *DaemonClient) RestoreSnapshot(ctx context.Context, orgID, appName string) (*daemon.SnapshotMetadata, error) {
	var out daemon.SnapshotMetadata
	path := "/v1/apps/" + url.PathEscape(orgID) + "/" + url.PathEscape(appName) + "/restore"
	if err := c.doJSON(ctx, http.MethodPost, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *DaemonClient) CloudLink(ctx context.Context, cpURL, code, label string) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodPost, "/v1/cloud/link",
		map[string]string{"cp_url": cpURL, "code": code, "label": label}, &out)
	return out, err
}

func (c *DaemonClient) CloudUnlink(ctx context.Context) error {
	return c.doJSON(ctx, http.MethodDelete, "/v1/cloud/link", nil, nil)
}

func (c *DaemonClient) CloudLinkStatus(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodGet, "/v1/cloud/link", nil, &out)
	return out, err
}

func (c *DaemonClient) PutBinding(ctx context.Context, b daemon.RepoBinding) (*daemon.RepoBinding, error) {
	var out daemon.RepoBinding
	if err := c.doJSON(ctx, http.MethodPut, "/v1/bindings", b, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *DaemonClient) DeleteBinding(ctx context.Context, repo, orgID string) error {
	q := url.Values{}
	q.Set("repo", repo)
	if orgID != "" {
		q.Set("org_id", orgID)
	}
	return c.doJSON(ctx, http.MethodDelete, "/v1/bindings?"+q.Encode(), nil, nil)
}

func (c *DaemonClient) ListBindings(ctx context.Context) ([]daemon.RepoBinding, error) {
	var out struct {
		Bindings []daemon.RepoBinding `json:"bindings"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/bindings", nil, &out); err != nil {
		return nil, err
	}
	return out.Bindings, nil
}

// --- alert rules + notification channels -----------------------------------

func (c *DaemonClient) ListAlerts(ctx context.Context, orgID string) ([]daemon.AlertStatus, error) {
	var out struct {
		Alerts []daemon.AlertStatus `json:"alerts"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/alerts?org_id="+url.QueryEscape(orgID), nil, &out); err != nil {
		return nil, err
	}
	return out.Alerts, nil
}

func (c *DaemonClient) PutAlert(ctx context.Context, rule daemon.AlertRule) (*daemon.AlertRule, error) {
	var out daemon.AlertRule
	if err := c.doJSON(ctx, http.MethodPost, "/v1/alerts", rule, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *DaemonClient) DeleteAlert(ctx context.Context, orgID, id string) error {
	return c.doJSON(ctx, http.MethodDelete,
		"/v1/alerts?org_id="+url.QueryEscape(orgID)+"&id="+url.QueryEscape(id), nil, nil)
}

func (c *DaemonClient) GetAlertChannel(ctx context.Context, orgID string) (*daemon.AlertChannel, error) {
	var out daemon.AlertChannel
	if err := c.doJSON(ctx, http.MethodGet,
		"/v1/alert-channels?org_id="+url.QueryEscape(orgID), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *DaemonClient) PutAlertChannel(ctx context.Context, orgID string, ch daemon.AlertChannel) (*daemon.AlertChannel, error) {
	var out daemon.AlertChannel
	body := map[string]string{
		"org_id": orgID,
		"kind":   ch.Kind,
		"url":    ch.URL,
		"email":  ch.Email,
		"secret": ch.Secret,
	}
	if err := c.doJSON(ctx, http.MethodPut, "/v1/alert-channels", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *DaemonClient) DeleteAlertChannel(ctx context.Context, orgID string) error {
	return c.doJSON(ctx, http.MethodDelete,
		"/v1/alert-channels?org_id="+url.QueryEscape(orgID), nil, nil)
}

func (c *DaemonClient) Rollback(ctx context.Context, orgID, appName string) (daemon.RouteEntry, error) {
	req := struct {
		OrgID   string `json:"org_id"`
		AppName string `json:"app_name"`
	}{
		OrgID:   orgID,
		AppName: appName,
	}
	var out daemon.RouteEntry
	if err := c.doJSON(ctx, http.MethodPost, "/v1/rollback", req, &out); err != nil {
		return daemon.RouteEntry{}, err
	}
	return out, nil
}

func (c *DaemonClient) Status(ctx context.Context, orgID, appName string) (daemon.AppStatus, error) {
	q := url.Values{}
	q.Set("org_id", orgID)
	q.Set("app_name", appName)
	var out daemon.AppStatus
	if err := c.doJSON(ctx, http.MethodGet, "/v1/status?"+q.Encode(), nil, &out); err != nil {
		return daemon.AppStatus{}, err
	}
	return out, nil
}

func (c *DaemonClient) SetMaxBudget(ctx context.Context, orgID, appName string, maxMonthlyUSD float64) (daemon.AppBudgetState, error) {
	req := struct {
		OrgID         string  `json:"org_id"`
		AppName       string  `json:"app_name"`
		MaxMonthlyUSD float64 `json:"max_monthly_usd"`
	}{
		OrgID:         orgID,
		AppName:       appName,
		MaxMonthlyUSD: maxMonthlyUSD,
	}
	var out daemon.AppBudgetState
	if err := c.doJSON(ctx, http.MethodPost, "/v1/meter", req, &out); err != nil {
		return daemon.AppBudgetState{}, err
	}
	return out, nil
}

func (c *DaemonClient) Rollover(ctx context.Context, ts time.Time, force bool) (int, error) {
	var req any
	if !ts.IsZero() || force {
		req = struct {
			Timestamp time.Time `json:"timestamp"`
			Force     bool      `json:"force,omitempty"`
		}{
			Timestamp: ts.UTC(),
			Force:     force,
		}
	}
	var out struct {
		RolledOver int    `json:"rolled_over"`
		Month      string `json:"month"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/v1/rollover", req, &out); err != nil {
		return 0, err
	}
	return out.RolledOver, nil
}

func (c *DaemonClient) Meter(ctx context.Context, orgID, appName string, deltaUSD float64) (daemon.AppBudgetState, error) {
	req := struct {
		OrgID    string  `json:"org_id"`
		AppName  string  `json:"app_name"`
		DeltaUSD float64 `json:"delta_usd"`
	}{
		OrgID:    orgID,
		AppName:  appName,
		DeltaUSD: deltaUSD,
	}
	var out daemon.AppBudgetState
	if err := c.doJSON(ctx, http.MethodPost, "/v1/meter", req, &out); err != nil {
		return daemon.AppBudgetState{}, err
	}
	return out, nil
}

func (c *DaemonClient) ListApps(ctx context.Context) ([]daemon.AppStatus, error) {
	var out struct {
		Apps []daemon.AppStatus `json:"apps"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/apps", nil, &out); err != nil {
		return nil, err
	}
	return out.Apps, nil
}

func (c *DaemonClient) Events(ctx context.Context, orgID, appName string, limit int) ([]daemon.AuditEvent, error) {
	q := url.Values{}
	if orgID != "" {
		q.Set("org_id", orgID)
	}
	if appName != "" {
		q.Set("app", appName)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/v1/events"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out struct {
		Events []daemon.AuditEvent `json:"events"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Events, nil
}

func (c *DaemonClient) DeleteApp(ctx context.Context, orgID, appName string) error {
	q := url.Values{}
	q.Set("org_id", orgID)
	q.Set("app", appName)
	return c.doJSON(ctx, http.MethodDelete, "/v1/apps?"+q.Encode(), nil, nil)
}

func (c *DaemonClient) SetCanaryWeight(ctx context.Context, orgID, appName string, standbyPct int) (daemon.RouteEntry, error) {
	req := struct {
		OrgID        string `json:"org_id"`
		AppName      string `json:"app_name"`
		CanaryWeight int    `json:"canary_weight"`
	}{
		OrgID:        orgID,
		AppName:      appName,
		CanaryWeight: standbyPct,
	}
	var out daemon.RouteEntry
	if err := c.doJSON(ctx, http.MethodPost, "/v1/canary", req, &out); err != nil {
		return daemon.RouteEntry{}, err
	}
	return out, nil
}

func (c *DaemonClient) ReconcileCanary(ctx context.Context, orgID, appName, healthPath string, timeoutMs int) (daemon.CanaryDecision, error) {
	req := struct {
		OrgID      string `json:"org_id"`
		AppName    string `json:"app_name"`
		HealthPath string `json:"health_path"`
		TimeoutMs  int    `json:"timeout_ms"`
	}{
		OrgID:      orgID,
		AppName:    appName,
		HealthPath: healthPath,
		TimeoutMs:  timeoutMs,
	}
	var out daemon.CanaryDecision
	if err := c.doJSON(ctx, http.MethodPost, "/v1/canary/reconcile", req, &out); err != nil {
		return daemon.CanaryDecision{}, err
	}
	return out, nil
}

// AppEnvKeys lists an app's env var names — values never leave the daemon.
func (c *DaemonClient) AppEnvKeys(ctx context.Context, orgID, appName string) ([]string, error) {
	path := fmt.Sprintf("/v1/apps/%s/%s/env", url.PathEscape(orgID), url.PathEscape(appName))
	var out struct {
		EnvKeys []string `json:"env_keys"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.EnvKeys, nil
}

// UpdateAppEnv merges set keys and removes unset keys; the daemon restarts
// running containers so values apply without a redeploy.
func (c *DaemonClient) UpdateAppEnv(ctx context.Context, orgID, appName string, set map[string]string, unset []string) ([]string, error) {
	path := fmt.Sprintf("/v1/apps/%s/%s/env", url.PathEscape(orgID), url.PathEscape(appName))
	req := struct {
		Env   map[string]string `json:"env,omitempty"`
		Unset []string          `json:"unset,omitempty"`
	}{Env: set, Unset: unset}
	var out struct {
		EnvKeys []string `json:"env_keys"`
	}
	if err := c.doJSON(ctx, http.MethodPut, path, req, &out); err != nil {
		return nil, err
	}
	return out.EnvKeys, nil
}

// RevealAppEnv returns env values to the authenticated caller — the audited
// reveal path (env_revealed event, key names only in the audit detail).
func (c *DaemonClient) RevealAppEnv(ctx context.Context, orgID, appName string) (map[string]string, error) {
	path := fmt.Sprintf("/v1/apps/%s/%s/env/reveal", url.PathEscape(orgID), url.PathEscape(appName))
	var out struct {
		Env map[string]string `json:"env"`
	}
	if err := c.doJSON(ctx, http.MethodPost, path, map[string]any{}, &out); err != nil {
		return nil, err
	}
	return out.Env, nil
}

func (c *DaemonClient) Logs(ctx context.Context, orgID, appName, releaseID string, tail int) (string, error) {
	q := url.Values{}
	q.Set("org_id", orgID)
	q.Set("app_name", appName)
	if releaseID != "" {
		q.Set("release_id", releaseID)
	}
	if tail > 0 {
		q.Set("tail", strconv.Itoa(tail))
	}
	var out struct {
		Logs string `json:"logs"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/logs?"+q.Encode(), nil, &out); err != nil {
		return "", err
	}
	return out.Logs, nil
}

func (c *DaemonClient) SetOrgQuota(ctx context.Context, orgID string, maxMonthlyUSD float64) (daemon.OrgSpendSummary, error) {
	req := struct {
		OrgID         string  `json:"org_id"`
		MaxMonthlyUSD float64 `json:"max_monthly_usd"`
	}{
		OrgID:         orgID,
		MaxMonthlyUSD: maxMonthlyUSD,
	}
	var out daemon.OrgSpendSummary
	if err := c.doJSON(ctx, http.MethodPost, "/v1/org-quota", req, &out); err != nil {
		return daemon.OrgSpendSummary{}, err
	}
	return out, nil
}

func (c *DaemonClient) OrgSummary(ctx context.Context, orgID string) (daemon.OrgSpendSummary, error) {
	q := url.Values{}
	q.Set("org_id", orgID)
	var out daemon.OrgSpendSummary
	if err := c.doJSON(ctx, http.MethodGet, "/v1/org-quota?"+q.Encode(), nil, &out); err != nil {
		return daemon.OrgSpendSummary{}, err
	}
	return out, nil
}

func (c *DaemonClient) PruneSnapshots(ctx context.Context, orgID, appName string, keepLast int) (int, error) {
	req := struct {
		OrgID    string `json:"org_id"`
		AppName  string `json:"app_name"`
		KeepLast int    `json:"keep_last"`
	}{
		OrgID:    orgID,
		AppName:  appName,
		KeepLast: keepLast,
	}
	var out struct {
		Pruned int `json:"pruned"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/v1/prune", req, &out); err != nil {
		return 0, err
	}
	return out.Pruned, nil
}

func (c *DaemonClient) RegisterNode(ctx context.Context, node daemon.WorkerNode) (daemon.WorkerNode, error) {
	var out daemon.WorkerNode
	if err := c.doJSON(ctx, http.MethodPost, "/v1/nodes/register", node, &out); err != nil {
		return daemon.WorkerNode{}, err
	}
	return out, nil
}

func (c *DaemonClient) ListNodes(ctx context.Context) ([]daemon.WorkerNode, error) {
	var out struct {
		Nodes []daemon.WorkerNode `json:"nodes"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/nodes", nil, &out); err != nil {
		return nil, err
	}
	return out.Nodes, nil
}

func (c *DaemonClient) HeartbeatNode(ctx context.Context, id string, activeApps int) (daemon.WorkerNode, error) {
	req := struct {
		ID         string `json:"id"`
		ActiveApps int    `json:"active_apps"`
	}{
		ID:         id,
		ActiveApps: activeApps,
	}
	var out daemon.WorkerNode
	if err := c.doJSON(ctx, http.MethodPost, "/v1/nodes/heartbeat", req, &out); err != nil {
		return daemon.WorkerNode{}, err
	}
	return out, nil
}

func (c *DaemonClient) RemoveNode(ctx context.Context, id string) error {
	q := url.Values{}
	q.Set("id", id)
	return c.doJSON(ctx, http.MethodDelete, "/v1/nodes?"+q.Encode(), nil, nil)
}

func (c *DaemonClient) SelectNode(ctx context.Context, region string) (daemon.WorkerNode, error) {
	path := "/v1/nodes/select"
	if region = strings.TrimSpace(region); region != "" {
		q := url.Values{}
		q.Set("region", region)
		path += "?" + q.Encode()
	}
	var out daemon.WorkerNode
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return daemon.WorkerNode{}, err
	}
	return out, nil
}

func (c *DaemonClient) DownloadBackup(ctx context.Context, orgID, appName, destPath string) error {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return errors.New("daemon base URL is empty")
	}
	if strings.TrimSpace(destPath) == "" {
		return errors.New("destPath is required")
	}

	q := url.Values{}
	q.Set("org_id", orgID)
	q.Set("app", appName)
	path := "/v1/backup?" + q.Encode()
	return c.getToFile(ctx, path, destPath, "backup")
}

// DownloadExport fetches the org export bundle (audit + snapshots +
// configs + bindings — the offboarding path, MOAT-SWITCH-03).
func (c *DaemonClient) DownloadExport(ctx context.Context, orgID, destPath string) error {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return errors.New("daemon base URL is empty")
	}
	if strings.TrimSpace(destPath) == "" {
		return errors.New("destPath is required")
	}

	q := url.Values{}
	q.Set("org_id", orgID)
	path := "/v1/export?" + q.Encode()
	return c.getToFile(ctx, path, destPath, "export")
}

// getToFile issues an authenticated GET and streams a 200 response to
// destPath atomically. kind labels error messages ("backup"/"export").
func (c *DaemonClient) getToFile(ctx context.Context, path, destPath, kind string) error {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return fmt.Errorf("build GET %s request: %w", path, err)
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	return writeDaemonFile(resp, path, destPath, kind)
}

// writeDaemonFile streams a successful daemon GET response into
// destPath via temp+rename; non-200 becomes a typed error.
func writeDaemonFile(resp *http.Response, path, destPath, kind string) error {
	if resp.StatusCode != http.StatusOK {
		rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		var errPayload struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rawResp, &errPayload)
		msg := strings.TrimSpace(errPayload.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(rawResp))
		}
		if msg != "" {
			return fmt.Errorf("daemon GET %s failed (status %d): %s", path, resp.StatusCode, msg)
		}
		return fmt.Errorf("daemon GET %s failed (status %d)", path, resp.StatusCode)
	}

	destDir := filepath.Dir(destPath)
	if err := os.MkdirAll(destDir, 0o750); err != nil {
		return fmt.Errorf("mkdir %q: %w", destDir, err)
	}
	tmpFile, err := os.CreateTemp(destDir, ".smallcloud-"+kind+"-*.tar.gz")
	if err != nil {
		return fmt.Errorf("create temp %s file: %w", kind, err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmpFile, resp.Body); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write %s archive: %w", kind, err)
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("chmod %s archive: %w", kind, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close %s archive: %w", kind, err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("rename %s archive %q: %w", kind, destPath, err)
	}
	cleanup = false
	return nil
}

func (c *DaemonClient) RestoreBackup(ctx context.Context, bundlePath string) (daemon.BackupManifest, error) {
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return daemon.BackupManifest{}, errors.New("daemon base URL is empty")
	}
	if strings.TrimSpace(bundlePath) == "" {
		return daemon.BackupManifest{}, errors.New("bundlePath is required")
	}

	f, err := os.Open(bundlePath)
	if err != nil {
		return daemon.BackupManifest{}, fmt.Errorf("open backup bundle %q: %w", bundlePath, err)
	}
	defer func() {
		_ = f.Close()
	}()

	const path = "/v1/restore"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, f)
	if err != nil {
		return daemon.BackupManifest{}, fmt.Errorf("build POST %s request: %w", path, err)
	}
	if info, statErr := f.Stat(); statErr == nil {
		req.ContentLength = info.Size()
	}
	req.Header.Set("Content-Type", "application/gzip")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return daemon.BackupManifest{}, fmt.Errorf("POST %s: %w", path, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return daemon.BackupManifest{}, fmt.Errorf("read POST %s response: %w", path, err)
	}

	if resp.StatusCode != http.StatusOK {
		var errPayload struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rawResp, &errPayload)
		msg := strings.TrimSpace(errPayload.Error)
		if msg == "" {
			msg = strings.TrimSpace(string(rawResp))
		}
		if msg != "" {
			return daemon.BackupManifest{}, fmt.Errorf("daemon POST %s failed (status %d): %s", path, resp.StatusCode, msg)
		}
		return daemon.BackupManifest{}, fmt.Errorf("daemon POST %s failed (status %d)", path, resp.StatusCode)
	}

	var manifest daemon.BackupManifest
	if err := json.Unmarshal(rawResp, &manifest); err != nil {
		return daemon.BackupManifest{}, fmt.Errorf("decode POST %s response: %w", path, err)
	}
	return manifest, nil
}
