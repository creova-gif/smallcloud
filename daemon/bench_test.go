package daemon

import (
	"archive/tar"
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/creova-gif/smallcloud/pkg/config"
)

func BenchmarkBudgetCheckAllowed(b *testing.B) {
	bt := NewBudgetTracker(nil)
	if err := bt.RegisterApp("org-alpha", "app-one", 25.0, 80.0); err != nil {
		b.Fatalf("RegisterApp: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := bt.CheckAllowed("org-alpha", "app-one"); err != nil {
			b.Fatalf("CheckAllowed: %v", err)
		}
	}
}

func BenchmarkCaddyRouterSwapAndRender(b *testing.B) {
	router := NewCaddyRouter()
	var rendered string

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		entry, err := router.SwapRoute("org-alpha", "app-one", "app.smallcloud.dev", fmt.Sprintf("v%d", i), "127.0.0.1:9001")
		if err != nil {
			b.Fatalf("SwapRoute: %v", err)
		}
		rendered = RenderCaddyfile(entry, "/healthz")
	}
	if rendered == "" {
		b.Fatal("expected non-empty rendered Caddyfile")
	}
}

func BenchmarkRateLimiterAllow(b *testing.B) {
	rl := NewRateLimiter(1_000_000_000, time.Minute)
	now := time.Now()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !rl.Allow("127.0.0.1", now) {
			b.Fatal("expected Allow to return true")
		}
	}
}

func BenchmarkConfigParseAndValidate(b *testing.B) {
	raw := `
[app]
name = "invoice-micro"
org_id = "org-indie-42"
domain = "invoices.smallcloud.dev"
port = 8080
healthcheck = "/healthz"

[resources]
cpu_millicores = 1000
memory_mb = 512

[budget]
max_monthly_usd = 5.00
alert_at_pct = 80.0
hard_stop = true

[storage]
sqlite_path = "/data/invoices.db"
replica_url = "gs://smallcloud-replicas/org-indie-42/invoice-micro"
sync_ms = 500
`

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cfg, err := config.Parse(strings.NewReader(raw))
		if err != nil {
			b.Fatalf("Parse: %v", err)
		}
		if err := cfg.Validate(); err != nil {
			b.Fatalf("Validate: %v", err)
		}
	}
}

// BenchmarkDeployPipeline measures the full control-plane deploy path —
// config validation → appdir/stage → AppMeta write → route swap + render →
// state persist — under NoopRuntime. Container start is excluded, so this
// is the daemon-side floor, not user-visible deploy time (which adds build
// + image pull + container boot on the runtime).
func BenchmarkDeployPipeline(b *testing.B) {
	d := NewDaemon(b.TempDir(), b.TempDir())
	cfg := sampleConfig()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := d.Deploy(cfg, fmt.Sprintf("v%d", i)); err != nil {
			b.Fatalf("Deploy: %v", err)
		}
	}
}

// BenchmarkColdDeployPipeline measures first-deploys: a fresh org/app every
// iteration (domain + app name unique), so no warm swap path applies.
func BenchmarkColdDeployPipeline(b *testing.B) {
	d := NewDaemon(b.TempDir(), b.TempDir())
	base := sampleConfig()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cfg := *base
		app := base.App
		app.Name = fmt.Sprintf("app-%d", i)
		app.Domain = fmt.Sprintf("app-%d.smallcloud.dev", i)
		cfg.App = app
		if _, err := d.Deploy(&cfg, "v1"); err != nil {
			b.Fatalf("Deploy: %v", err)
		}
	}
}

// BenchmarkSourceStage measures tar upload staging: stream → temp extract
// → sha256 → atomic promote into the content-addressed store. Workload is a
// reproducible ~4-file Go app tree (~1.2KB) — the classic small-cloud deploy.
func BenchmarkSourceStage(b *testing.B) {
	dir := b.TempDir()
	store := NewSourceStore(dir+"/src", 0)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	files := map[string]string{
		"go.mod":          "module example.com/x\n",
		"main.go":         "package main\nfunc main() {}\n",
		"Dockerfile":      "FROM golang:alpine\nCOPY . .\n",
		"smallcloud.toml": "[app]\nname = \"x\"\n",
	}
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			b.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			b.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		b.Fatal(err)
	}
	payload := buf.Bytes()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Unique app per iteration → fresh store path (dedup would return early).
		if _, _, err := store.StageUpload("org", fmt.Sprintf("app-%d", i), "", bytes.NewReader(payload)); err != nil {
			b.Fatalf("StageUpload: %v", err)
		}
	}
}
