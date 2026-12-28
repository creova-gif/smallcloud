// Package agent is the versioned boundary between AI agents and the daemon.
// Tool inputs are flat primitives mapped into internal types at the edge —
// internal structs (config.Config, RouteEntry internals) are never serialized
// to the contract wholesale (finding A2).
package agent

// SchemaVersion is the agent contract version embedded in every result.
const SchemaVersion = "v1"

type DeployInput struct {
	OrgID         string            `json:"org_id" jsonschema:"tenant org slug"`
	AppName       string            `json:"app_name" jsonschema:"app slug"`
	Domain        string            `json:"domain" jsonschema:"public hostname to route"`
	Port          int               `json:"port" jsonschema:"container port the app listens on"`
	Healthcheck   string            `json:"healthcheck,omitempty" jsonschema:"HTTP path checked before routing traffic"`
	Runtime       string            `json:"runtime,omitempty" jsonschema:"detected runtime (dockerfile, go, node, static)"`
	ReleaseID     string            `json:"release_id,omitempty" jsonschema:"idempotency key — reuse returns the recorded deployment"`
	SourceRef     string            `json:"source_ref,omitempty" jsonschema:"sha256:... ref from a prior source upload"`
	CPUMillicores int               `json:"cpu_millicores,omitempty" jsonschema:"default 500"`
	MemoryMB      int               `json:"memory_mb,omitempty" jsonschema:"default 256"`
	MaxMonthlyUSD float64           `json:"max_monthly_usd,omitempty" jsonschema:"spend cap — default 5.00"`
	Env           map[string]string `json:"env,omitempty" jsonschema:"container env vars"`
}

type DeployResult struct {
	Schema     string `json:"schema"`
	ReleaseID  string `json:"release_id"`
	Upstream   string `json:"upstream"`
	Domain     string `json:"domain"`
	Color      string `json:"color"`
	DeployMS   int64  `json:"deploy_ms"`
	Idempotent bool   `json:"idempotent"`
}

type AppSummary struct {
	OrgID           string  `json:"org_id"`
	AppName         string  `json:"app_name"`
	Domain          string  `json:"domain"`
	ActiveReleaseID string  `json:"active_release_id"`
	Halted          bool    `json:"halted"`
	CurrentUSD      float64 `json:"current_usd"`
	MaxMonthlyUSD   float64 `json:"max_monthly_usd"`
}

type StatusResult struct {
	Schema    string     `json:"schema"`
	App       AppSummary `json:"app"`
	StandbyID string     `json:"standby_release_id,omitempty"`
	CanaryPct int        `json:"canary_pct"`
}

type LogsInput struct {
	OrgID      string `json:"org_id"`
	AppName    string `json:"app_name"`
	ReleaseID  string `json:"release_id,omitempty" jsonschema:"default: active release"`
	Tail       int    `json:"tail,omitempty" jsonschema:"default 100"`
	ErrorsOnly bool   `json:"errors_only,omitempty" jsonschema:"only error-pattern lines"`
}

type LogsResult struct {
	Schema    string `json:"schema"`
	ReleaseID string `json:"release_id"`
	Lines     int    `json:"lines"`
	Logs      string `json:"logs"`
}

type BudgetResult struct {
	Schema        string  `json:"schema"`
	OrgID         string  `json:"org_id"`
	AppName       string  `json:"app_name"`
	CurrentUSD    float64 `json:"current_usd"`
	MaxMonthlyUSD float64 `json:"max_monthly_usd"`
	Halted        bool    `json:"halted"`
}

type RollbackResult struct {
	Schema          string `json:"schema"`
	ActiveReleaseID string `json:"active_release_id"`
	Upstream        string `json:"upstream"`
}

type EventResult struct {
	Schema string         `json:"schema"`
	Events []EventSummary `json:"events"`
}

type EventSummary struct {
	Type      string `json:"type"`
	OrgID     string `json:"org_id,omitempty"`
	AppName   string `json:"app_name,omitempty"`
	ReleaseID string `json:"release_id,omitempty"`
	Detail    string `json:"detail,omitempty"`
	At        string `json:"at,omitempty"`
}

type GenericInput struct {
	OrgID   string `json:"org_id"`
	AppName string `json:"app_name"`
}

// EnvSetInput is the env_set tool's argument contract — one tool covers
// `env set` and `env unset` (unset keys ride the same audited path).
type EnvSetInput struct {
	OrgID   string            `json:"org_id"`
	AppName string            `json:"app_name"`
	Set     map[string]string `json:"set,omitempty" jsonschema:"key/value pairs to merge"`
	Unset   []string          `json:"unset,omitempty" jsonschema:"key names to remove"`
}

type DestroyResult struct {
	Schema  string `json:"schema"`
	Deleted bool   `json:"deleted"`
}

type BudgetSetInput struct {
	OrgID         string  `json:"org_id"`
	AppName       string  `json:"app_name"`
	MaxMonthlyUSD float64 `json:"max_monthly_usd" jsonschema:"new monthly cap in USD"`
}

// PreviewInput is the preview_deploy tool's argument contract.
type PreviewInput struct {
	OrgID      string  `json:"org_id"`
	AppName    string  `json:"app_name"`
	PreviewID  string  `json:"preview_id,omitempty"`
	TTLSeconds int     `json:"ttl_seconds,omitempty"`
	MaxUSD     float64 `json:"max_usd,omitempty"`
	ReleaseID  string  `json:"release_id,omitempty"`
	SourceRef  string  `json:"source_ref,omitempty"`
}

// PreviewResult is the versioned preview boundary type — never serializes
// internal state wholesale (A2).
type PreviewResult struct {
	Schema    string `json:"schema"`
	PreviewID string `json:"preview_id"`
	Slug      string `json:"slug"`
	URL       string `json:"url"`
	ExpiresAt string `json:"expires_at"`
}

// PreviewDeleteInput is the preview_delete tool's argument contract.
type PreviewDeleteInput struct {
	OrgID     string `json:"org_id"`
	AppName   string `json:"app_name"`
	PreviewID string `json:"preview_id"`
}

// BindInput is the gitops_bind tool's argument contract.
type BindInput struct {
	Repo    string `json:"repo"`
	OrgID   string `json:"org_id"`
	AppName string `json:"app_name"`
	Branch  string `json:"branch,omitempty"`
}

// UnbindInput is the gitops_unbind tool's argument contract.
type UnbindInput struct {
	Repo  string `json:"repo"`
	OrgID string `json:"org_id,omitempty" jsonschema:" owning org — required for org-scoped tokens"`
}

// TokenCreateInput is the token_create tool's argument contract.
type TokenCreateInput struct {
	Label    string `json:"label,omitempty"`
	OrgScope string `json:"org_scope,omitempty"`
	AppScope string `json:"app_scope,omitempty"`
}

// TokenRevokeInput is the token_revoke tool's argument contract.
type TokenRevokeInput struct {
	ID string `json:"id"`
}

// AlertListInput is the alert_list tool's argument contract.
type AlertListInput struct {
	OrgID string `json:"org_id"`
}

// AlertSetInput is the alert_set tool's argument contract.
type AlertSetInput struct {
	OrgID     string  `json:"org_id"`
	AppName   string  `json:"app_name,omitempty"` // empty = every app in the org
	Metric    string  `json:"metric"`             // budget_spend_pct | budget_spend_usd | app_halted
	Op        string  `json:"op"`                 // gte | gt | lte | lt | eq | neq
	Threshold float64 `json:"threshold"`
	Severity  string  `json:"severity,omitempty"` // info | warning | critical (default warning)
}

// AlertDeleteInput is the alert_delete tool's argument contract.
type AlertDeleteInput struct {
	OrgID string `json:"org_id"`
	ID    string `json:"id"`
}

// AlertChannelInput is the shared contract for channel get/delete.
type AlertChannelInput struct {
	OrgID string `json:"org_id"`
}

// AlertChannelSetInput is the alert_channel_set tool's argument contract.
// Secret is write-only — responses never echo it. kind is "webhook"
// (default, requires url) or "email" (requires email; delivered via the
// daemon's SMALLCLOUD_SMTP_* relay).
type AlertChannelSetInput struct {
	OrgID  string `json:"org_id"`
	Kind   string `json:"kind,omitempty"`
	URL    string `json:"url,omitempty"`
	Email  string `json:"email,omitempty"`
	Secret string `json:"secret,omitempty"`
}
