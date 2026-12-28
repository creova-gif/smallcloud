package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/creova-gif/smallcloud/daemon"
	"github.com/creova-gif/smallcloud/pkg/config"
)

// Backend is the narrow surface the tool layer needs — *cli.DaemonClient
// implements it; tests substitute a fake. Tools validate inputs before
// calling through; they are not pass-throughs (finding A2).
type Backend interface {
	DeployWithSource(ctx context.Context, cfg *config.Config, releaseID, sourceRef string) (*daemon.DeploymentResult, error)
	Status(ctx context.Context, orgID, appName string) (daemon.AppStatus, error)
	ListApps(ctx context.Context) ([]daemon.AppStatus, error)
	Rollback(ctx context.Context, orgID, appName string) (daemon.RouteEntry, error)
	SetMaxBudget(ctx context.Context, orgID, appName string, maxMonthlyUSD float64) (daemon.AppBudgetState, error)
	Logs(ctx context.Context, orgID, appName, releaseID string, tail int) (string, error)
	DeleteApp(ctx context.Context, orgID, appName string) error
	Events(ctx context.Context, orgID, appName string, limit int) ([]daemon.AuditEvent, error)
	DeployPreview(ctx context.Context, req daemon.PreviewRequest) (*daemon.PreviewResult, error)
	DeletePreview(ctx context.Context, orgID, appName, previewID string) error
	ListPreviews(ctx context.Context, orgID, appName string) ([]daemon.PreviewResult, error)
	PutBinding(ctx context.Context, b daemon.RepoBinding) (*daemon.RepoBinding, error)
	DeleteBinding(ctx context.Context, repo, orgID string) error
	ListBindings(ctx context.Context) ([]daemon.RepoBinding, error)
	Drill(ctx context.Context, orgID, appName string) (*daemon.DrillReceipt, error)
	MintToken(ctx context.Context, label, orgScope, appScope string) (string, *daemon.TokenRecord, error)
	RevokeToken(ctx context.Context, id string) error
	ListTokens(ctx context.Context) ([]daemon.TokenRecord, error)
	ListAlerts(ctx context.Context, orgID string) ([]daemon.AlertStatus, error)
	PutAlert(ctx context.Context, rule daemon.AlertRule) (*daemon.AlertRule, error)
	DeleteAlert(ctx context.Context, orgID, id string) error
	GetAlertChannel(ctx context.Context, orgID string) (*daemon.AlertChannel, error)
	PutAlertChannel(ctx context.Context, orgID string, ch daemon.AlertChannel) (*daemon.AlertChannel, error)
	DeleteAlertChannel(ctx context.Context, orgID string) error
	AppEnvKeys(ctx context.Context, orgID, appName string) ([]string, error)
	UpdateAppEnv(ctx context.Context, orgID, appName string, set map[string]string, unset []string) ([]string, error)
}

// toolErr surfaces a stable wire code first — agents match on the prefix.
func toolErr(err error) error {
	return fmt.Errorf("%s: %s", CodeForError(err), err.Error())
}

func textResult(v string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: v}}}
}

var slugRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,62})$`)

func requireSlug(name, v string) error {
	if !slugRE.MatchString(v) {
		return fmt.Errorf("%s: %s must be a lowercase slug (a-z0-9-)", CodeValidation, name)
	}
	return nil
}

func validatePair(orgID, appName string) error {
	if err := requireSlug("org_id", orgID); err != nil {
		return err
	}
	return requireSlug("app_name", appName)
}

func statusOut(st daemon.AppStatus) StatusResult {
	return StatusResult{
		Schema: SchemaVersion,
		App: AppSummary{
			OrgID:           st.OrgID,
			AppName:         st.AppName,
			Domain:          st.Route.Domain,
			ActiveReleaseID: st.Route.ActiveReleaseID,
			Halted:          st.Budget.Halted,
			CurrentUSD:      st.Budget.CurrentUSD,
			MaxMonthlyUSD:   st.Budget.MaxMonthlyUSD,
		},
		StandbyID: st.Route.StandbyReleaseID,
		CanaryPct: st.Route.CanaryWeight,
	}
}

// NewServer builds the MCP server over a backend.
func NewServer(b Backend) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "smallcloud",
		Version: SchemaVersion,
	}, nil)

	mcp.AddTool(srv, &mcp.Tool{Name: "gitops_bind", Description: "bind a GitHub repo to an app for webhook deploys"},
		func(ctx context.Context, req *mcp.CallToolRequest, in BindInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			if strings.TrimSpace(in.Repo) == "" {
				return nil, nil, errors.New(CodeValidation + ": repo is required (owner/name)")
			}
			out, err := b.PutBinding(ctx, daemon.RepoBinding{Repo: in.Repo, OrgID: in.OrgID, AppName: in.AppName, Branch: in.Branch})
			if err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult(fmt.Sprintf("bound %s → %s/%s", out.Repo, out.OrgID, out.AppName)), map[string]any{"binding": out, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "gitops_unbind", Description: "remove a repo binding"},
		func(ctx context.Context, req *mcp.CallToolRequest, in UnbindInput) (*mcp.CallToolResult, any, error) {
			if strings.TrimSpace(in.Repo) == "" {
				return nil, nil, errors.New(CodeValidation + ": repo is required")
			}
			if err := b.DeleteBinding(ctx, in.Repo, in.OrgID); err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult("unbound " + in.Repo), map[string]any{"deleted": in.Repo, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "gitops_bindings", Description: "list repo bindings"},
		func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
			out, err := b.ListBindings(ctx)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult(fmt.Sprintf("%d bindings", len(out))), map[string]any{"bindings": out, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "litestream_drill", Description: "failover drill — emits a measured RPO receipt"},
		func(ctx context.Context, req *mcp.CallToolRequest, in GenericInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			out, err := b.Drill(ctx, in.OrgID, in.AppName)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult(fmt.Sprintf("drill %s/%s: rpo_bound=%dms restored=%v", out.OrgID, out.AppName, out.RPOBoundMs, out.RestoredRunning)),
				map[string]any{"receipt": out, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "token_create", Description: "mint a scoped API token (secret shown once)"},
		func(ctx context.Context, req *mcp.CallToolRequest, in TokenCreateInput) (*mcp.CallToolResult, any, error) {
			secret, rec, err := b.MintToken(ctx, in.Label, in.OrgScope, in.AppScope)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult(fmt.Sprintf("minted %s (org=%s)", rec.ID, rec.OrgScope)),
				map[string]any{"token": secret, "record": rec, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "token_list", Description: "list token records (secrets are never shown)"},
		func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
			out, err := b.ListTokens(ctx)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult(fmt.Sprintf("%d tokens", len(out))), map[string]any{"tokens": out, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "token_revoke", Description: "revoke a token by id"},
		func(ctx context.Context, req *mcp.CallToolRequest, in TokenRevokeInput) (*mcp.CallToolResult, any, error) {
			if strings.TrimSpace(in.ID) == "" {
				return nil, nil, errors.New(CodeValidation + ": id is required")
			}
			if err := b.RevokeToken(ctx, in.ID); err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult("revoked " + in.ID), map[string]any{"revoked": in.ID, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "preview_deploy", Description: "create an ephemeral preview app at its own URL (TTL-bound)"},
		func(ctx context.Context, req *mcp.CallToolRequest, in PreviewInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			res, err := b.DeployPreview(ctx, daemon.PreviewRequest{
				OrgID:      in.OrgID,
				AppName:    in.AppName,
				PreviewID:  in.PreviewID,
				TTLSeconds: in.TTLSeconds,
				MaxUSD:     in.MaxUSD,
				ReleaseID:  in.ReleaseID,
				SourceRef:  in.SourceRef,
			})
			if err != nil {
				return nil, nil, toolErr(err)
			}
			out := PreviewResult{Schema: SchemaVersion, PreviewID: res.PreviewID, Slug: res.Slug, URL: res.URL, ExpiresAt: res.ExpiresAt.Format("2006-01-02T15:04:05Z")}
			return textResult(fmt.Sprintf("preview %s → %s (expires %s)", out.Slug, out.URL, out.ExpiresAt)), out, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "preview_list", Description: "list live previews of an app"},
		func(ctx context.Context, req *mcp.CallToolRequest, in GenericInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			out, err := b.ListPreviews(ctx, in.OrgID, in.AppName)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult(fmt.Sprintf("%d previews", len(out))), map[string]any{"previews": out, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "preview_delete", Description: "delete a preview by id or slug"},
		func(ctx context.Context, req *mcp.CallToolRequest, in PreviewDeleteInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			if strings.TrimSpace(in.PreviewID) == "" {
				return nil, nil, errors.New(CodeValidation + ": preview_id is required")
			}
			if err := b.DeletePreview(ctx, in.OrgID, in.AppName, in.PreviewID); err != nil {
				return nil, nil, toolErr(err)
			}
			out := map[string]any{"deleted": in.PreviewID, "schema": SchemaVersion}
			return textResult("deleted preview " + in.PreviewID), out, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "deploy", Description: "deploy or redeploy an app (idempotent by release_id)"},
		func(ctx context.Context, req *mcp.CallToolRequest, in DeployInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			if strings.TrimSpace(in.Domain) == "" {
				return nil, nil, errors.New(CodeValidation + ": domain is required")
			}
			if in.Port < 1 || in.Port > 65535 {
				return nil, nil, errors.New(CodeValidation + ": port must be 1-65535")
			}
			cfg := &config.Config{}
			cfg.App.OrgID = in.OrgID
			cfg.App.Name = in.AppName
			cfg.App.Domain = in.Domain
			cfg.App.Port = in.Port
			cfg.App.Healthcheck = in.Healthcheck
			cfg.App.Runtime = in.Runtime
			cfg.Resources.CPUMillicores = in.CPUMillicores
			cfg.Resources.MemoryMB = in.MemoryMB
			cfg.Budget.MaxMonthlyUSD = in.MaxMonthlyUSD
			cfg.Env = in.Env
			// DeployInput omits several config fields and zero-values the
			// rest — apply the same defaults config.Parse uses so a minimal
			// call produces a valid config instead of failing Validate().
			if cfg.App.Healthcheck == "" {
				cfg.App.Healthcheck = "/healthz"
			}
			if cfg.App.Runtime == "" {
				cfg.App.Runtime = "auto"
			}
			if cfg.Resources.CPUMillicores == 0 {
				cfg.Resources.CPUMillicores = 500
			}
			if cfg.Resources.MemoryMB == 0 {
				cfg.Resources.MemoryMB = 256
			}
			if cfg.Budget.MaxMonthlyUSD == 0 {
				cfg.Budget.MaxMonthlyUSD = 5.00
			}
			if cfg.Budget.AlertAtPct == 0 {
				cfg.Budget.AlertAtPct = 80.0
			}
			cfg.Budget.HardStop = true
			if cfg.Storage.SQLitePath == "" {
				cfg.Storage.SQLitePath = "/data/app.db"
			}
			if cfg.Storage.SyncMs == 0 {
				cfg.Storage.SyncMs = 1000
			}
			res, err := b.DeployWithSource(ctx, cfg, in.ReleaseID, in.SourceRef)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			out := DeployResult{
				Schema:    SchemaVersion,
				ReleaseID: res.ReleaseID,
				Upstream:  res.Upstream,
				Color:     string(res.ActiveColor),
				DeployMS:  res.DeployTimeMs,
			}
			return textResult(fmt.Sprintf("deployed %s/%s release=%s", in.OrgID, in.AppName, out.ReleaseID)), out, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "status", Description: "app status: active release, route, budget"},
		func(ctx context.Context, req *mcp.CallToolRequest, in GenericInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			st, err := b.Status(ctx, in.OrgID, in.AppName)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			out := statusOut(st)
			return textResult(fmt.Sprintf("%s/%s active=%s halted=%v", st.OrgID, st.AppName, out.App.ActiveReleaseID, out.App.Halted)), out, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "list_apps", Description: "list all deployed apps"},
		func(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, any, error) {
			apps, err := b.ListApps(ctx)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			out := make([]AppSummary, 0, len(apps))
			for _, st := range apps {
				out = append(out, statusOut(st).App)
			}
			return textResult(fmt.Sprintf("%d apps", len(out))), map[string]any{"schema": SchemaVersion, "apps": out}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "logs", Description: "container logs; errors_only filters to error lines"},
		func(ctx context.Context, req *mcp.CallToolRequest, in LogsInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			releaseID := in.ReleaseID
			if releaseID == "" {
				st, err := b.Status(ctx, in.OrgID, in.AppName)
				if err != nil {
					return nil, nil, toolErr(err)
				}
				releaseID = st.Route.ActiveReleaseID
			}
			tail := in.Tail
			if tail <= 0 {
				tail = 100
			}
			raw, err := b.Logs(ctx, in.OrgID, in.AppName, releaseID, tail)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			if in.ErrorsOnly {
				raw = FilterErrorLines(raw)
			}
			out := LogsResult{Schema: SchemaVersion, ReleaseID: releaseID, Logs: raw, Lines: strings.Count(raw, "\n") + 1}
			return textResult(raw), out, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "rollback", Description: "swap traffic back to the standby release"},
		func(ctx context.Context, req *mcp.CallToolRequest, in GenericInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			rt, err := b.Rollback(ctx, in.OrgID, in.AppName)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			out := RollbackResult{Schema: SchemaVersion, ActiveReleaseID: rt.ActiveReleaseID, Upstream: rt.ActiveUpstream}
			return textResult("rolled back to " + out.ActiveReleaseID), out, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "env_list", Description: "app env var names — values are never returned"},
		func(ctx context.Context, req *mcp.CallToolRequest, in GenericInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			keys, err := b.AppEnvKeys(ctx, in.OrgID, in.AppName)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult(strings.Join(keys, "\n")), map[string]any{"env_keys": keys, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "env_set", Description: "merge env vars into an app and restart its containers"},
		func(ctx context.Context, req *mcp.CallToolRequest, in EnvSetInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			if len(in.Set) == 0 && len(in.Unset) == 0 {
				return nil, nil, errors.New(CodeValidation + ": set or unset is required")
			}
			keys, err := b.UpdateAppEnv(ctx, in.OrgID, in.AppName, in.Set, in.Unset)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult(fmt.Sprintf("env updated for %s/%s (%d keys)", in.OrgID, in.AppName, len(keys))), map[string]any{"env_keys": keys, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "budget_get", Description: "current spend vs monthly cap"},
		func(ctx context.Context, req *mcp.CallToolRequest, in GenericInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			st, err := b.Status(ctx, in.OrgID, in.AppName)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			out := BudgetResult{Schema: SchemaVersion, OrgID: st.OrgID, AppName: st.AppName,
				CurrentUSD: st.Budget.CurrentUSD, MaxMonthlyUSD: st.Budget.MaxMonthlyUSD, Halted: st.Budget.Halted}
			return textResult(fmt.Sprintf("spend=$%.2f cap=$%.2f halted=%v", out.CurrentUSD, out.MaxMonthlyUSD, out.Halted)), out, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "budget_set", Description: "raise or lower the monthly spend cap"},
		func(ctx context.Context, req *mcp.CallToolRequest, in BudgetSetInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			if in.MaxMonthlyUSD <= 0 {
				return nil, nil, errors.New(CodeValidation + ": max_monthly_usd must be > 0")
			}
			bs, err := b.SetMaxBudget(ctx, in.OrgID, in.AppName, in.MaxMonthlyUSD)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			out := BudgetResult{Schema: SchemaVersion, OrgID: in.OrgID, AppName: in.AppName,
				CurrentUSD: bs.CurrentUSD, MaxMonthlyUSD: bs.MaxMonthlyUSD, Halted: bs.Halted}
			return textResult(fmt.Sprintf("cap=$%.2f halted=%v", out.MaxMonthlyUSD, out.Halted)), out, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "destroy", Description: "stop containers, remove route and app metadata"},
		func(ctx context.Context, req *mcp.CallToolRequest, in GenericInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			if err := b.DeleteApp(ctx, in.OrgID, in.AppName); err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult("destroyed"), DestroyResult{Schema: SchemaVersion, Deleted: true}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "events", Description: "recent daemon audit events for an app"},
		func(ctx context.Context, req *mcp.CallToolRequest, in GenericInput) (*mcp.CallToolResult, any, error) {
			if err := validatePair(in.OrgID, in.AppName); err != nil {
				return nil, nil, err
			}
			evs, err := b.Events(ctx, in.OrgID, in.AppName, 50)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			out := EventResult{Schema: SchemaVersion}
			for _, e := range evs {
				out.Events = append(out.Events, EventSummary{
					Type: e.Type, OrgID: e.OrgID, AppName: e.AppName,
					ReleaseID: e.ReleaseID, Detail: e.Detail, At: e.Timestamp.Format("2006-01-02T15:04:05Z07:00"),
				})
			}
			return textResult(fmt.Sprintf("%d events", len(out.Events))), out, nil
		})

	// --- alert rules + notification channels --------------------------------

	mcp.AddTool(srv, &mcp.Tool{Name: "alert_list", Description: "list alert rules with live firing state"},
		func(ctx context.Context, req *mcp.CallToolRequest, in AlertListInput) (*mcp.CallToolResult, any, error) {
			if err := requireSlug("org_id", in.OrgID); err != nil {
				return nil, nil, err
			}
			out, err := b.ListAlerts(ctx, in.OrgID)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult(fmt.Sprintf("%d alert rules", len(out))), map[string]any{"alerts": out, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "alert_set", Description: "create or update an alert rule (metric op threshold; app_name empty = org-wide)"},
		func(ctx context.Context, req *mcp.CallToolRequest, in AlertSetInput) (*mcp.CallToolResult, any, error) {
			if err := requireSlug("org_id", in.OrgID); err != nil {
				return nil, nil, err
			}
			if in.AppName != "" {
				if err := requireSlug("app_name", in.AppName); err != nil {
					return nil, nil, err
				}
			}
			sev := in.Severity
			if sev == "" {
				sev = "warning"
			}
			rule := daemon.AlertRule{
				OrgID: in.OrgID, AppName: in.AppName, Metric: in.Metric, Op: in.Op,
				Threshold: in.Threshold, Severity: sev, Enabled: true,
			}
			out, err := b.PutAlert(ctx, rule)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult(fmt.Sprintf("rule %s armed (%s %s %.2f)", out.ID, out.Metric, out.Op, out.Threshold)),
				map[string]any{"rule": out, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "alert_delete", Description: "delete an alert rule by id"},
		func(ctx context.Context, req *mcp.CallToolRequest, in AlertDeleteInput) (*mcp.CallToolResult, any, error) {
			if err := requireSlug("org_id", in.OrgID); err != nil {
				return nil, nil, err
			}
			if strings.TrimSpace(in.ID) == "" {
				return nil, nil, errors.New(CodeValidation + ": id is required")
			}
			if err := b.DeleteAlert(ctx, in.OrgID, in.ID); err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult("deleted " + in.ID), map[string]any{"deleted": in.ID, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "alert_channel_get", Description: "get the org's alert webhook channel (secret is never returned)"},
		func(ctx context.Context, req *mcp.CallToolRequest, in AlertChannelInput) (*mcp.CallToolResult, any, error) {
			if err := requireSlug("org_id", in.OrgID); err != nil {
				return nil, nil, err
			}
			out, err := b.GetAlertChannel(ctx, in.OrgID)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult("channel " + out.URL), map[string]any{"channel": out, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "alert_channel_set", Description: "set the org's alert channel — webhook (url + optional HMAC secret) or email (kind=email + email address, delivered via the daemon's SMTP relay)"},
		func(ctx context.Context, req *mcp.CallToolRequest, in AlertChannelSetInput) (*mcp.CallToolResult, any, error) {
			if err := requireSlug("org_id", in.OrgID); err != nil {
				return nil, nil, err
			}
			kind := in.Kind
			if kind == "" {
				kind = "webhook"
			}
			ch := daemon.AlertChannel{Kind: kind, URL: in.URL, Email: in.Email, Secret: in.Secret}
			if kind == "email" {
				if ch.Email == "" {
					return nil, nil, errors.New(CodeValidation + ": email required when kind=email")
				}
			} else if !strings.HasPrefix(in.URL, "https://") && !strings.HasPrefix(in.URL, "http://") {
				return nil, nil, errors.New(CodeValidation + ": url must be http(s)")
			}
			out, err := b.PutAlertChannel(ctx, in.OrgID, ch)
			if err != nil {
				return nil, nil, toolErr(err)
			}
			target := out.URL
			if out.IsEmail() {
				target = out.Email
			}
			return textResult("channel set: " + target), map[string]any{"channel": out, "schema": SchemaVersion}, nil
		})

	mcp.AddTool(srv, &mcp.Tool{Name: "alert_channel_delete", Description: "remove the org's alert webhook channel"},
		func(ctx context.Context, req *mcp.CallToolRequest, in AlertChannelInput) (*mcp.CallToolResult, any, error) {
			if err := requireSlug("org_id", in.OrgID); err != nil {
				return nil, nil, err
			}
			if err := b.DeleteAlertChannel(ctx, in.OrgID); err != nil {
				return nil, nil, toolErr(err)
			}
			return textResult("channel deleted"), map[string]any{"deleted": in.OrgID, "schema": SchemaVersion}, nil
		})

	return srv
}

var errLineRE = regexp.MustCompile(`(?i)\b(error|panic|fatal|traceback|exception|failed|failure)\b|HTTP/1\.1" 5\d\d`)

// FilterErrorLines keeps lines matching error patterns — shared by
// `logs --errors` and the MCP logs tool.
func FilterErrorLines(logs string) string {
	lines := strings.Split(logs, "\n")
	var kept []string
	for _, l := range lines {
		if errLineRE.MatchString(l) {
			kept = append(kept, l)
		}
	}
	return strings.Join(kept, "\n")
}

// Serve runs the MCP server on stdio until ctx ends.
func Serve(ctx context.Context, b Backend) error {
	return NewServer(b).Run(ctx, &mcp.StdioTransport{})
}

// NewStreamableHandler exposes the MCP surface over streamable HTTP —
// the transport EXP-A deferred until a TLS mechanism landed on the daemon
// (EXP-B). Stateless mode: no session IDs, GET/DELETE 405; each request
// gets a fresh server over the caller's request-derived backend so
// credentials resolve per tool call, never cached across clients.
func NewStreamableHandler(getBackend func(*http.Request) Backend) http.Handler {
	return mcp.NewStreamableHTTPHandler(
		func(r *http.Request) *mcp.Server { return NewServer(getBackend(r)) },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}
