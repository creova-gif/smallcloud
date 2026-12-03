package agent

// Capability is one agent-reachable operation. The registry is the single
// source of truth for the MCP tool list, the CLI command surface it maps to,
// and the /v1 route it calls — a drift test walks the mux and CLI switch to
// prove all three stay aligned (finding A6).
type Capability struct {
	ID          string // stable capability id
	MCPTool     string // tool name exposed over MCP; empty = not exposed
	CLI         string // `smallcloud <cli>` subcommand
	Route       string // daemon route ("METHOD /path")
	Description string
}

// Registry is the Phase-1 capability surface. Mutation tools map 1:1 to
// existing /v1 routes; none of them bypass auth, validation, or persistence.
var Registry = []Capability{
	{ID: "deploy", MCPTool: "deploy", CLI: "deploy", Route: "POST /v1/deploy",
		Description: "deploy or redeploy an app (idempotent by release_id)"},
	{ID: "status", MCPTool: "status", CLI: "status", Route: "GET /v1/status",
		Description: "app status: active release, route, budget"},
	{ID: "list_apps", MCPTool: "list_apps", CLI: "list", Route: "GET /v1/apps",
		Description: "list all deployed apps"},
	{ID: "logs", MCPTool: "logs", CLI: "logs", Route: "GET /v1/logs",
		Description: "container logs; errors_only filters to error lines"},
	{ID: "rollback", MCPTool: "rollback", CLI: "rollback", Route: "POST /v1/rollback",
		Description: "swap traffic back to the standby release"},
	{ID: "budget_get", MCPTool: "budget_get", CLI: "budget", Route: "GET /v1/status",
		Description: "current spend vs monthly cap"},
	{ID: "budget_set", MCPTool: "budget_set", CLI: "budget set", Route: "POST /v1/meter",
		Description: "raise or lower the monthly spend cap"},
	{ID: "destroy", MCPTool: "destroy", CLI: "destroy", Route: "DELETE /v1/apps",
		Description: "stop containers, remove route and app metadata"},
	{ID: "events", MCPTool: "events", CLI: "events", Route: "GET /v1/events",
		Description: "recent daemon audit events for an app"},
	{ID: "upload_source", MCPTool: "", CLI: "deploy --source", Route: "PUT /v1/apps/{org}/{app}/source",
		Description: "tar upload staged to a sha256-addressed build dir (CLI-side in Phase 1)"},
	{ID: "preview_deploy", MCPTool: "preview_deploy", CLI: "deploy --preview", Route: "POST /v1/preview",
		Description: "ephemeral preview app at its own URL, TTL auto-teardown"},
	{ID: "preview_list", MCPTool: "preview_list", CLI: "previews", Route: "GET /v1/previews",
		Description: "list live previews of an app"},
	{ID: "preview_delete", MCPTool: "preview_delete", CLI: "preview-delete", Route: "DELETE /v1/preview",
		Description: "delete a preview by id or slug"},
	{ID: "gitops_bind", MCPTool: "gitops_bind", CLI: "bind", Route: "PUT /v1/bindings",
		Description: "bind a GitHub repo to an app for webhook deploys"},
	{ID: "gitops_unbind", MCPTool: "gitops_unbind", CLI: "unbind", Route: "DELETE /v1/bindings",
		Description: "remove a repo binding"},
	{ID: "gitops_bindings", MCPTool: "gitops_bindings", CLI: "bindings", Route: "GET /v1/bindings",
		Description: "list repo bindings"},
	{ID: "litestream_drill", MCPTool: "litestream_drill", CLI: "drill", Route: "POST /v1/drill",
		Description: "failover drill — stop app, measure replica lag, emit RPO receipt"},
	{ID: "token_create", MCPTool: "token_create", CLI: "token", Route: "PUT /v1/tokens",
		Description: "mint a scoped API token"},
	{ID: "token_list", MCPTool: "token_list", CLI: "token", Route: "GET /v1/tokens",
		Description: "list token records"},
	{ID: "token_revoke", MCPTool: "token_revoke", CLI: "token", Route: "DELETE /v1/tokens",
		Description: "revoke a token by id"},
	{ID: "alert_list", MCPTool: "alert_list", CLI: "alerts", Route: "GET /v1/alerts",
		Description: "list alert rules with live firing state"},
	{ID: "alert_set", MCPTool: "alert_set", CLI: "alert-add", Route: "POST /v1/alerts",
		Description: "create or update an alert rule"},
	{ID: "alert_delete", MCPTool: "alert_delete", CLI: "alert-del", Route: "DELETE /v1/alerts",
		Description: "delete an alert rule by id"},
	{ID: "alert_channel_get", MCPTool: "alert_channel_get", CLI: "alert-channel", Route: "GET /v1/alert-channels",
		Description: "get the org's alert webhook channel (secret never returned)"},
	{ID: "alert_channel_set", MCPTool: "alert_channel_set", CLI: "alert-channel-set", Route: "PUT /v1/alert-channels",
		Description: "set the org's alert webhook URL + optional HMAC secret"},
	{ID: "alert_channel_delete", MCPTool: "alert_channel_delete", CLI: "alert-channel-del", Route: "DELETE /v1/alert-channels",
		Description: "remove the org's alert webhook channel"},
	{ID: "env_list", MCPTool: "env_list", CLI: "env", Route: "GET /v1/apps/{org}/{app}/env",
		Description: "app env var names — values never returned"},
	{ID: "env_set", MCPTool: "env_set", CLI: "env set", Route: "PUT /v1/apps/{org}/{app}/env",
		Description: "merge/unset app env vars; containers restart to apply"},
}
