package agent

import (
	"context"
	"errors"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/creova-gif/smallcloud/daemon"
	"github.com/creova-gif/smallcloud/pkg/config"
)

type fakeBackend struct {
	deployRes *daemon.DeploymentResult
	deployErr error
	deployCfg *config.Config
	status    daemon.AppStatus
	statusErr error
	apps      []daemon.AppStatus
	logs      string
	route     daemon.RouteEntry
	budget    daemon.AppBudgetState
	events    []daemon.AuditEvent
	calls     []string
}

func (f *fakeBackend) DeployWithSource(_ context.Context, cfg *config.Config, releaseID, sourceRef string) (*daemon.DeploymentResult, error) {
	f.calls = append(f.calls, "deploy")
	f.deployCfg = cfg
	return f.deployRes, f.deployErr
}
func (f *fakeBackend) Status(_ context.Context, orgID, appName string) (daemon.AppStatus, error) {
	f.calls = append(f.calls, "status")
	return f.status, f.statusErr
}
func (f *fakeBackend) ListApps(_ context.Context) ([]daemon.AppStatus, error) {
	f.calls = append(f.calls, "list")
	return f.apps, nil
}
func (f *fakeBackend) Rollback(_ context.Context, _, _ string) (daemon.RouteEntry, error) {
	f.calls = append(f.calls, "rollback")
	return f.route, nil
}
func (f *fakeBackend) SetMaxBudget(_ context.Context, _, _ string, _ float64) (daemon.AppBudgetState, error) {
	f.calls = append(f.calls, "budget_set")
	return f.budget, nil
}
func (f *fakeBackend) Logs(_ context.Context, _, _, _ string, _ int) (string, error) {
	f.calls = append(f.calls, "logs")
	return f.logs, nil
}
func (f *fakeBackend) DeleteApp(_ context.Context, _, _ string) error {
	f.calls = append(f.calls, "destroy")
	return nil
}
func (f *fakeBackend) Events(_ context.Context, _, _ string, _ int) ([]daemon.AuditEvent, error) {
	f.calls = append(f.calls, "events")
	return f.events, nil
}
func (f *fakeBackend) DeployPreview(_ context.Context, req daemon.PreviewRequest) (*daemon.PreviewResult, error) {
	f.calls = append(f.calls, "preview_deploy")
	return &daemon.PreviewResult{PreviewID: "p1", Slug: req.AppName + "-p" + req.PreviewID, URL: "https://x.preview.dev"}, nil
}
func (f *fakeBackend) DeletePreview(_ context.Context, _, _, _ string) error {
	f.calls = append(f.calls, "preview_delete")
	return nil
}
func (f *fakeBackend) ListPreviews(_ context.Context, _, _ string) ([]daemon.PreviewResult, error) {
	f.calls = append(f.calls, "preview_list")
	return nil, nil
}
func (f *fakeBackend) PutBinding(_ context.Context, b daemon.RepoBinding) (*daemon.RepoBinding, error) {
	f.calls = append(f.calls, "gitops_bind")
	return &b, nil
}
func (f *fakeBackend) DeleteBinding(_ context.Context, _, _ string) error {
	f.calls = append(f.calls, "gitops_unbind")
	return nil
}
func (f *fakeBackend) MintToken(_ context.Context, _, org, app string) (string, *daemon.TokenRecord, error) {
	f.calls = append(f.calls, "token_create")
	return "sc_test", &daemon.TokenRecord{ID: "tok_1", OrgScope: org, AppScope: app}, nil
}
func (f *fakeBackend) RevokeToken(_ context.Context, _ string) error {
	f.calls = append(f.calls, "token_revoke")
	return nil
}
func (f *fakeBackend) ListTokens(_ context.Context) ([]daemon.TokenRecord, error) {
	f.calls = append(f.calls, "token_list")
	return nil, nil
}
func (f *fakeBackend) Drill(_ context.Context, _, _ string) (*daemon.DrillReceipt, error) {
	f.calls = append(f.calls, "litestream_drill")
	return &daemon.DrillReceipt{RPOBoundMs: 12, RestoredRunning: true}, nil
}
func (f *fakeBackend) ListBindings(_ context.Context) ([]daemon.RepoBinding, error) {
	f.calls = append(f.calls, "gitops_bindings")
	return nil, nil
}
func (f *fakeBackend) ListAlerts(_ context.Context, orgID string) ([]daemon.AlertStatus, error) {
	f.calls = append(f.calls, "alert_list")
	return []daemon.AlertStatus{{AlertRule: daemon.AlertRule{ID: "al_1", OrgID: orgID, Metric: "budget_spend_usd", Op: "gte", Threshold: 50, Severity: "warning", Enabled: true}}}, nil
}
func (f *fakeBackend) PutAlert(_ context.Context, rule daemon.AlertRule) (*daemon.AlertRule, error) {
	f.calls = append(f.calls, "alert_set")
	rule.ID = "al_new"
	return &rule, nil
}
func (f *fakeBackend) DeleteAlert(_ context.Context, _, id string) error {
	f.calls = append(f.calls, "alert_delete")
	return nil
}
func (f *fakeBackend) GetAlertChannel(_ context.Context, orgID string) (*daemon.AlertChannel, error) {
	f.calls = append(f.calls, "alert_channel_get")
	return &daemon.AlertChannel{OrgID: orgID, URL: "https://hooks.example.com/x"}, nil
}
func (f *fakeBackend) PutAlertChannel(_ context.Context, orgID, rawURL, _ string) (*daemon.AlertChannel, error) {
	f.calls = append(f.calls, "alert_channel_set")
	return &daemon.AlertChannel{OrgID: orgID, URL: rawURL}, nil
}
func (f *fakeBackend) DeleteAlertChannel(_ context.Context, orgID string) error {
	f.calls = append(f.calls, "alert_channel_delete")
	return nil
}
func (f *fakeBackend) AppEnvKeys(_ context.Context, orgID, appName string) ([]string, error) {
	f.calls = append(f.calls, "env_list")
	return []string{"API_KEY", "DB_URL"}, nil
}
func (f *fakeBackend) UpdateAppEnv(_ context.Context, orgID, appName string, set map[string]string, unset []string) ([]string, error) {
	f.calls = append(f.calls, "env_set")
	return []string{"API_KEY", "DB_URL", "NEW_KEY"}, nil
}

func connect(t *testing.T, b Backend) *mcp.ClientSession {
	t.Helper()
	st, ct := mcp.NewInMemoryTransports()
	srv := NewServer(b)
	go func() {
		_ = srv.Run(context.Background(), st)
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	sess, err := client.Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func callTool(t *testing.T, sess *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	return res
}

func TestMCPStatusToolEndToEnd(t *testing.T) {
	b := &fakeBackend{status: daemon.AppStatus{
		OrgID: "acme", AppName: "web",
		Route:  daemon.RouteEntry{Domain: "web.acme.example", ActiveReleaseID: "v3"},
		Budget: daemon.AppBudgetState{CurrentUSD: 1.25, MaxMonthlyUSD: 5.0},
	}}
	sess := connect(t, b)
	res := callTool(t, sess, "status", map[string]any{"org_id": "acme", "app_name": "web"})
	if res.IsError {
		t.Fatalf("status tool errored: %+v", res.Content)
	}
	if len(b.calls) != 1 || b.calls[0] != "status" {
		t.Fatalf("backend calls: %v", b.calls)
	}
}

func TestMCPDeployToolAppliesDefaults(t *testing.T) {
	b := &fakeBackend{deployRes: &daemon.DeploymentResult{ReleaseID: "v1"}}
	sess := connect(t, b)
	res := callTool(t, sess, "deploy", map[string]any{
		"org_id": "acme", "app_name": "web", "domain": "web.acme.example", "port": 8080,
	})
	if res.IsError {
		t.Fatalf("deploy tool errored: %+v", res.Content)
	}
	cfg := b.deployCfg
	if cfg == nil {
		t.Fatal("backend never received a config")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("minimal deploy produced invalid config: %v", err)
	}
	if cfg.Resources.CPUMillicores != 500 || cfg.Resources.MemoryMB != 256 ||
		cfg.Budget.MaxMonthlyUSD != 5.00 || cfg.App.Runtime != "auto" ||
		cfg.App.Healthcheck != "/healthz" {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
}

func TestMCPToolValidationRejectsBadSlug(t *testing.T) {
	b := &fakeBackend{}
	sess := connect(t, b)
	res := callTool(t, sess, "status", map[string]any{"org_id": "ACME!!", "app_name": "web"})
	if !res.IsError {
		t.Fatal("expected tool error for invalid slug")
	}
	text, _ := res.Content[0].(*mcp.TextContent)
	if !strings.Contains(text.Text, CodeValidation) {
		t.Fatalf("expected VALIDATION code, got: %s", text.Text)
	}
	if len(b.calls) != 0 {
		t.Fatalf("validation must reject before backend call: %v", b.calls)
	}
}

func TestMCPToolMapsSentinelToCode(t *testing.T) {
	b := &fakeBackend{statusErr: daemon.ErrNoRouteFound}
	sess := connect(t, b)
	res := callTool(t, sess, "status", map[string]any{"org_id": "acme", "app_name": "ghost"})
	if !res.IsError {
		t.Fatal("expected tool error")
	}
	text, _ := res.Content[0].(*mcp.TextContent)
	if !strings.HasPrefix(text.Text, CodeNotFound) {
		t.Fatalf("expected NOT_FOUND prefix, got: %s", text.Text)
	}
}

func TestMCPLogsErrorsOnly(t *testing.T) {
	b := &fakeBackend{logs: "info: started\nerror: boom\ninfo: ok\npanic: bad"}
	sess := connect(t, b)
	res := callTool(t, sess, "logs", map[string]any{"org_id": "acme", "app_name": "web", "release_id": "v1", "errors_only": true})
	if res.IsError {
		t.Fatalf("logs tool errored")
	}
	text, _ := res.Content[0].(*mcp.TextContent)
	if strings.Contains(text.Text, "info:") || !strings.Contains(text.Text, "error: boom") || !strings.Contains(text.Text, "panic: bad") {
		t.Fatalf("errors_only filter wrong:\n%s", text.Text)
	}
}

func TestRegistryDrift(t *testing.T) {
	// The registry claims to name real CLI subcommands and real mux routes.
	// Scan the sources so a rename anywhere trips this test (finding A6).
	serverSrc, err := os.ReadFile("../daemon/server.go")
	if err != nil {
		t.Fatalf("read server.go: %v", err)
	}
	cliSrc, err := os.ReadFile("../cli/cli.go")
	if err != nil {
		t.Fatalf("read cli.go: %v", err)
	}
	routeRE := regexp.MustCompile(`HandleFunc\("([A-Z]+ [^"]+)"`)
	muxRoutes := map[string]bool{}
	for _, m := range routeRE.FindAllStringSubmatch(string(serverSrc), -1) {
		muxRoutes[m[1]] = true
	}
	caseRE := regexp.MustCompile(`case "([a-z-]+)"`)
	cliCmds := map[string]bool{}
	for _, m := range caseRE.FindAllStringSubmatch(string(cliSrc), -1) {
		cliCmds[m[1]] = true
	}
	for _, cap := range Registry {
		if cap.MCPTool == "" && cap.ID != "upload_source" {
			t.Errorf("capability %s has no MCP tool", cap.ID)
		}
		if cap.Route != "" {
			// Registry uses "METHOD /path" like the mux registrations.
			norm := strings.TrimPrefix(cap.Route, "METHOD ")
			if !muxRoutes[cap.Route] && !muxRoutes[norm] {
				t.Errorf("capability %s route %q not registered in mux", cap.ID, cap.Route)
			}
		}
		if cap.CLI != "" {
			first := strings.Fields(cap.CLI)[0]
			if !cliCmds[first] {
				t.Errorf("capability %s CLI %q has no `case` in cli.go", cap.ID, cap.CLI)
			}
		}
	}
}

func TestSchemaBoundaryNoInternalTypes(t *testing.T) {
	// Boundary types must not serialize internal structs (finding A2):
	// every exported field resolves to primitives or other agent types.
	boundaryTypes := []any{
		DeployInput{}, DeployResult{}, AppSummary{}, StatusResult{},
		LogsInput{}, LogsResult{}, BudgetResult{}, RollbackResult{},
		EventResult{}, EventSummary{}, GenericInput{}, DestroyResult{}, BudgetSetInput{},
	}
	for _, bt := range boundaryTypes {
		rt := reflect.TypeOf(bt)
		for i := 0; i < rt.NumField(); i++ {
			ft := rt.Field(i).Type
			pkg := ft.PkgPath()
			if ft.Kind() == reflect.Map {
				pkg = ft.Elem().PkgPath()
			}
			if strings.HasPrefix(pkg, "github.com/creova-gif/smallcloud/daemon") ||
				strings.HasPrefix(pkg, "github.com/creova-gif/smallcloud/pkg/config") {
				t.Errorf("%s.%s leaks internal type %s", rt.Name(), rt.Field(i).Name, ft)
			}
		}
	}
}

func TestCodeForError(t *testing.T) {
	cases := map[error]string{
		daemon.ErrNoRouteFound:     CodeNotFound,
		daemon.ErrSourceNotFound:   CodeNotFound,
		daemon.ErrDomainConflict:   CodeDomainConflict,
		daemon.ErrBudgetExceeded:   CodeBudgetExceeded,
		daemon.ErrSourceTooLarge:   CodeSourceTooLarge,
		daemon.ErrSourceInvalid:    CodeSourceInvalid,
		daemon.ErrNoStandbyRelease: CodeNoStandby,
		errors.New("mystery"):      CodeUpstream,
	}
	for err, want := range cases {
		if got := CodeForError(err); got != want {
			t.Errorf("CodeForError(%v) = %s, want %s", err, got, want)
		}
	}
}

func TestFilterErrorLines(t *testing.T) {
	in := strings.Join([]string{
		"2026-01-01 info: starting",
		"2026-01-01 error: connection refused",
		"2026-01-01 warn: retry",
		"panic: nil pointer",
		`127.0.0.1 - - "GET / HTTP/1.1" 502 -`,
		"done",
	}, "\n")
	out := FilterErrorLines(in)
	if strings.Contains(out, "info:") || strings.Contains(out, "done") {
		t.Fatalf("kept non-error lines:\n%s", out)
	}
	for _, want := range []string{"error: connection refused", "panic: nil pointer", "502"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

func TestMCPAlertTools(t *testing.T) {
	b := &fakeBackend{}
	sess := connect(t, b)

	res := callTool(t, sess, "alert_list", map[string]any{"org_id": "acme"})
	if res.IsError {
		t.Fatalf("alert_list errored: %+v", res.Content)
	}
	res = callTool(t, sess, "alert_set", map[string]any{
		"org_id": "acme", "app_name": "web", "metric": "budget_spend_usd",
		"op": "gte", "threshold": 50, "severity": "critical"})
	if res.IsError {
		t.Fatalf("alert_set errored: %+v", res.Content)
	}
	res = callTool(t, sess, "alert_channel_set", map[string]any{
		"org_id": "acme", "url": "https://hooks.example.com/x", "secret": "s3"})
	if res.IsError {
		t.Fatalf("alert_channel_set errored: %+v", res.Content)
	}
	// Secret must never appear in the tool result.
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok && strings.Contains(tc.Text, "s3") {
			t.Fatalf("secret leaked in tool output: %s", tc.Text)
		}
	}
	res = callTool(t, sess, "alert_channel_get", map[string]any{"org_id": "acme"})
	if res.IsError {
		t.Fatalf("alert_channel_get errored: %+v", res.Content)
	}
	res = callTool(t, sess, "alert_delete", map[string]any{"org_id": "acme", "id": "al_1"})
	if res.IsError {
		t.Fatalf("alert_delete errored: %+v", res.Content)
	}
	res = callTool(t, sess, "alert_channel_delete", map[string]any{"org_id": "acme"})
	if res.IsError {
		t.Fatalf("alert_channel_delete errored: %+v", res.Content)
	}
	want := []string{"alert_list", "alert_set", "alert_channel_set", "alert_channel_get", "alert_delete", "alert_channel_delete"}
	if len(b.calls) != len(want) {
		t.Fatalf("backend calls: %v", b.calls)
	}
	for i, w := range want {
		if b.calls[i] != w {
			t.Fatalf("call %d: got %q want %q (%v)", i, b.calls[i], w, b.calls)
		}
	}
}

func TestMCPEnvTools(t *testing.T) {
	b := &fakeBackend{}
	sess := connect(t, b)

	res := callTool(t, sess, "env_list", map[string]any{"org_id": "acme", "app_name": "web"})
	if res.IsError {
		t.Fatalf("env_list errored: %+v", res.Content)
	}
	// Names only — the fake returns names; assert no value-shaped leak path
	// by checking the result mentions a key name.
	found := false
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok && strings.Contains(tc.Text, "API_KEY") {
			found = true
		}
	}
	if !found {
		t.Fatalf("env_list missing key names: %+v", res.Content)
	}

	res = callTool(t, sess, "env_set", map[string]any{
		"org_id": "acme", "app_name": "web",
		"set":   map[string]any{"NEW_KEY": "v"},
		"unset": []string{"OLD_KEY"},
	})
	if res.IsError {
		t.Fatalf("env_set errored: %+v", res.Content)
	}

	// Validation: empty set+unset rejected before backend.
	before := len(b.calls)
	res = callTool(t, sess, "env_set", map[string]any{"org_id": "acme", "app_name": "web"})
	if !res.IsError {
		t.Fatal("env_set with no changes should error")
	}
	if len(b.calls) != before {
		t.Fatal("env_set reached backend despite invalid input")
	}

	want := []string{"env_list", "env_set"}
	if len(b.calls) != len(want) {
		t.Fatalf("backend calls: %v", b.calls)
	}
	for i, w := range want {
		if b.calls[i] != w {
			t.Fatalf("call %d = %s, want %s", i, b.calls[i], w)
		}
	}
}
