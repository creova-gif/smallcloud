package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeAppDir(t *testing.T, extraToml string) string {
	t.Helper()
	dir := t.TempDir()
	toml := `[app]
name = "cost-app"
org_id = "acme"
domain = "cost.acme.example"
port = 8080

[budget]
max_monthly_usd = 10.00
` + extraToml
	if err := os.WriteFile(filepath.Join(dir, "smallcloud.toml"), []byte(toml), 0o600); err != nil {
		t.Fatalf("write toml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatalf("write Dockerfile: %v", err)
	}
	return dir
}

func TestCLIOpen(t *testing.T) {
	dir := writeAppDir(t, "")

	var printOut bytes.Buffer
	if err := Run([]string{"open", dir, "--print"}, t.TempDir(), &printOut); err != nil {
		t.Fatalf("open --print failed: %v", err)
	}
	var res map[string]string
	if err := json.Unmarshal(printOut.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal open result: %v", err)
	}
	if res["opened"] != "https://cost.acme.example" {
		t.Fatalf("unexpected opened URL: %q", res["opened"])
	}

	var gotURL string
	old := openBrowser
	openBrowser = func(url string) error {
		gotURL = url
		return nil
	}
	defer func() { openBrowser = old }()

	var out bytes.Buffer
	if err := Run([]string{"open", dir}, t.TempDir(), &out); err != nil {
		t.Fatalf("open failed: %v", err)
	}
	if gotURL != "https://cost.acme.example" {
		t.Fatalf("browser received %q, want https://cost.acme.example", gotURL)
	}
}

func TestCLICosts(t *testing.T) {
	dir := writeAppDir(t, "")
	stateDir := t.TempDir()

	var deployOut bytes.Buffer
	if err := Run([]string{"deploy", dir, "v1"}, stateDir, &deployOut); err != nil {
		t.Fatalf("deploy failed: %v", err)
	}

	var out bytes.Buffer
	if err := Run([]string{"costs"}, stateDir, &out); err != nil {
		t.Fatalf("costs failed: %v", err)
	}
	var res struct {
		Apps []struct {
			OrgID         string  `json:"org_id"`
			AppName       string  `json:"app_name"`
			MaxMonthlyUSD float64 `json:"max_monthly_usd"`
		} `json:"apps"`
		Orgs []struct {
			OrgID    string `json:"org_id"`
			AppCount int    `json:"app_count"`
		} `json:"orgs"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal costs: %v", err)
	}
	if len(res.Apps) != 1 || res.Apps[0].AppName != "cost-app" || res.Apps[0].MaxMonthlyUSD != 10.0 {
		t.Fatalf("unexpected apps cost lines: %+v", res.Apps)
	}
	if len(res.Orgs) != 1 || res.Orgs[0].OrgID != "acme" || res.Orgs[0].AppCount != 1 {
		t.Fatalf("unexpected org rollup: %+v", res.Orgs)
	}
}

func TestCLIConfigLintAndSchema(t *testing.T) {
	dir := writeAppDir(t, "")

	var okOut bytes.Buffer
	if err := Run([]string{"config", "lint", dir}, t.TempDir(), &okOut); err != nil {
		t.Fatalf("config lint on valid dir failed: %v", err)
	}
	var lintRes map[string]any
	if err := json.Unmarshal(okOut.Bytes(), &lintRes); err != nil {
		t.Fatalf("unmarshal lint result: %v", err)
	}
	if lintRes["valid"] != true {
		t.Fatalf("expected valid=true, got %+v", lintRes)
	}

	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "smallcloud.toml"), []byte("[app]\nname = 42\n"), 0o600); err != nil {
		t.Fatalf("write bad toml: %v", err)
	}
	if err := Run([]string{"config", "lint", badDir}, t.TempDir(), &bytes.Buffer{}); err == nil {
		t.Fatal("expected config lint to fail on invalid toml")
	}

	var schemaOut bytes.Buffer
	if err := Run([]string{"config", "schema"}, t.TempDir(), &schemaOut); err != nil {
		t.Fatalf("config schema failed: %v", err)
	}
	var schema map[string]any
	if err := json.Unmarshal(schemaOut.Bytes(), &schema); err != nil {
		t.Fatalf("schema output is not valid JSON: %v", err)
	}
	if schema["title"] != "smallcloud.toml" {
		t.Fatalf("unexpected schema title: %v", schema["title"])
	}

	if err := Run([]string{"config"}, t.TempDir(), &bytes.Buffer{}); err == nil {
		t.Fatal("expected bare `config` to fail with usage")
	}
}

func TestCLICompletion(t *testing.T) {
	for _, tc := range []struct {
		shell string
		want  string
	}{
		{"bash", "complete -F _smallcloud smallcloud"},
		{"zsh", "#compdef smallcloud"},
		{"fish", "__fish_seen_subcommand_from"},
	} {
		var out bytes.Buffer
		if err := Run([]string{"completion", tc.shell}, t.TempDir(), &out); err != nil {
			t.Fatalf("completion %s failed: %v", tc.shell, err)
		}
		if !strings.Contains(out.String(), tc.want) {
			t.Fatalf("completion %s missing %q, got:\n%s", tc.shell, tc.want, out.String())
		}
		if !strings.Contains(out.String(), "deploy") || !strings.Contains(out.String(), "costs") {
			t.Fatalf("completion %s missing commands, got:\n%s", tc.shell, out.String())
		}
	}

	var out bytes.Buffer
	if err := Run([]string{"completion", "powershell"}, t.TempDir(), &out); err == nil {
		t.Fatal("expected unsupported shell to fail")
	}
}

func TestCLIDeployStagesAndEnvExample(t *testing.T) {
	dir := writeAppDir(t, `
[env]
STRIPE_KEY = "sk_live_secret"
DATABASE_URL = "sqlite:///app.db"
`)
	stateDir := t.TempDir()

	old := progressOut
	var progress bytes.Buffer
	progressOut = &progress
	defer func() { progressOut = old }()

	var out bytes.Buffer
	if err := Run([]string{"deploy", dir, "v1"}, stateDir, &out); err != nil {
		t.Fatalf("deploy failed: %v", err)
	}

	for _, want := range []string{"==> package", "==> env-example", "==> release v1", "==> save-state", "==> done"} {
		if !strings.Contains(progress.String(), want) {
			t.Fatalf("progress output missing %q, got:\n%s", want, progress.String())
		}
	}

	example, err := os.ReadFile(filepath.Join(dir, ".env.example"))
	if err != nil {
		t.Fatalf("expected .env.example to exist: %v", err)
	}
	content := string(example)
	for _, want := range []string{"DATABASE_URL=", "STRIPE_KEY="} {
		if !strings.Contains(content, want) {
			t.Fatalf(".env.example missing %q, got:\n%s", want, content)
		}
	}
	if strings.Contains(content, "sk_live_secret") {
		t.Fatalf(".env.example leaked a secret value:\n%s", content)
	}
}
