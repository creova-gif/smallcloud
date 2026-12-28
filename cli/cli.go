package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creova-gif/smallcloud/agent"
	"github.com/creova-gif/smallcloud/daemon"
	"github.com/creova-gif/smallcloud/pkg/config"
	"github.com/creova-gif/smallcloud/pkg/core"
	"github.com/creova-gif/smallcloud/templates"
)

var Version = core.Version

type BundleManifest struct {
	Config        *config.Config `json:"config"`
	Dockerfile    string         `json:"dockerfile"`
	Caddyfile     string         `json:"caddyfile"`
	LitestreamYML string         `json:"litestream_yml"`
}

type EvalReport struct {
	DeployLatencyMs      int64   `json:"deploy_latency_ms"`
	DeployThresholdMs    int64   `json:"deploy_threshold_ms"`
	ColdStartLatencyMs   int64   `json:"cold_start_latency_ms"`
	ColdStartThresholdMs int64   `json:"cold_start_threshold_ms"`
	HardStopEnforcement  float64 `json:"hard_stop_enforcement_pct"`
	DataLossBytes        int64   `json:"data_loss_bytes"`
	ZeroDowntimeSwap     bool    `json:"zero_downtime_swap"`
	Passed               bool    `json:"passed"`
}

// generateAPIToken returns a fresh random bearer token — used when serve
// mode binds loopback without SMALLCLOUD_API_TOKEN so the listener never
// runs unauthenticated (fail-closed, D15).
func generateAPIToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func PackageApp(appDir string) (*BundleManifest, error) {
	tomlPath := filepath.Join(appDir, "smallcloud.toml")
	cfg, err := config.LoadFile(tomlPath)
	if err != nil {
		return nil, fmt.Errorf("load smallcloud.toml: %w", err)
	}

	dockerfilePath := filepath.Join(appDir, "Dockerfile")
	dfBytes, err := os.ReadFile(dockerfilePath)
	if err != nil {
		// Zero-config (EXP-C): runtime != dockerfile means the daemon
		// generates the build — a missing Dockerfile is legal.
		if strings.EqualFold(strings.TrimSpace(cfg.App.Runtime), "dockerfile") {
			return nil, fmt.Errorf("read Dockerfile: %w", err)
		}
		dfBytes = nil
	}

	route := daemon.RouteEntry{
		OrgID:           cfg.App.OrgID,
		AppName:         cfg.App.Name,
		Domain:          cfg.App.Domain,
		ActiveColor:     daemon.ColorBlue,
		ActiveReleaseID: "v1",
		ActiveUpstream:  fmt.Sprintf("127.0.0.1:%d", cfg.App.Port),
	}
	caddyfile := daemon.RenderCaddyfile(route, cfg.App.Healthcheck)

	replicaURL := cfg.Storage.ReplicaURL
	if replicaURL == "" {
		replicaURL = fmt.Sprintf("gs://smallcloud-replicas/%s/%s", cfg.App.OrgID, cfg.App.Name)
	}
	litestreamYML := fmt.Sprintf("dbs:\n  - path: %s\n    replicas:\n      - url: %s\n        sync-interval: %dms\n",
		cfg.Storage.SQLitePath, replicaURL, cfg.Storage.SyncMs)

	return &BundleManifest{
		Config:        cfg,
		Dockerfile:    string(dfBytes),
		Caddyfile:     caddyfile,
		LitestreamYML: litestreamYML,
	}, nil
}

// tarAppDir streams an uncompressed tar of appDir for the source-upload
// pipeline (EXP-0). Excludes VCS/dependency/vendored noise and local env
// files — secrets travel via config.Env, never in the bundle.
func tarAppDir(dir string) (io.Reader, error) {
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	skip := map[string]bool{".git": true, "node_modules": true, "__pycache__": true, ".smallcloud": true}
	err = filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := e.Name()
		if skip[name] || name == ".env" || strings.HasPrefix(name, ".env.") {
			if e.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		// Skip non-regular entries entirely — symlinks, fifos and device
		// nodes would be written as tar headers the daemon's source
		// validator rejects (SOURCE_INVALID on every deploy).
		if !info.Mode().IsRegular() && !e.IsDir() {
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("tar %s: %w", root, err)
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}

func RunEvalSuite(workDir string) (*EvalReport, error) {
	cgRoot := filepath.Join(workDir, "cgroups")
	repRoot := filepath.Join(workDir, "replicas")
	d := daemon.NewDaemon(cgRoot, repRoot)

	cfg := &config.Config{
		App: config.AppConfig{
			Name:        "eval-saas",
			OrgID:       "org-eval",
			Domain:      "eval.smallcloud.dev",
			Port:        8000,
			Healthcheck: "/healthz",
			Runtime:     "dockerfile",
		},
		Resources: config.ResourcesConfig{
			CPUMillicores: 500,
			MemoryMB:      256,
		},
		Budget: config.BudgetConfig{
			MaxMonthlyUSD: 5.00,
			AlertAtPct:    80.0,
			HardStop:      true,
		},
		Storage: config.StorageConfig{
			SQLitePath: "/data/eval.db",
			ReplicaURL: "gs://smallcloud-replicas/org-eval/eval-saas",
			SyncMs:     500,
		},
	}

	t0 := time.Now()
	res1, err := d.Deploy(cfg, "v1.0.0")
	if err != nil {
		return nil, fmt.Errorf("eval deploy v1: %w", err)
	}
	deployMs := time.Since(t0).Milliseconds()

	tSwap := time.Now()
	res2, err := d.Deploy(cfg, "v1.1.0")
	if err != nil {
		return nil, fmt.Errorf("eval deploy v1.1: %w", err)
	}
	rolled, err := d.Rollback(cfg.App.OrgID, cfg.App.Name)
	if err != nil {
		return nil, fmt.Errorf("eval rollback: %w", err)
	}
	coldStartMs := time.Since(tSwap).Milliseconds()
	zeroDowntime := res1.ActiveColor == daemon.ColorBlue && res2.ActiveColor == daemon.ColorGreen && rolled.ActiveReleaseID == "v1.0.0"

	dbFile := filepath.Join(workDir, "eval.db")
	payload := []byte("SQLite format 3\x00---smallcloud-eval-wal-frame-verified---")
	if err := os.WriteFile(dbFile, payload, 0o600); err != nil {
		return nil, err
	}
	if _, err := d.Storage().SyncWAL(cfg.App.OrgID, cfg.App.Name, dbFile); err != nil {
		return nil, err
	}
	if err := os.Remove(dbFile); err != nil {
		return nil, err
	}
	if _, err := d.Storage().Restore(cfg.App.OrgID, cfg.App.Name, dbFile); err != nil {
		return nil, err
	}
	restored, err := os.ReadFile(dbFile)
	if err != nil {
		return nil, err
	}
	dataLossBytes := int64(len(payload) - len(restored))
	if !bytes.Equal(payload, restored) && dataLossBytes == 0 {
		dataLossBytes = int64(len(payload))
	}

	blockedCount := 0
	_, spendErr := d.RecordSpend(cfg.App.OrgID, cfg.App.Name, 5.00)
	if errors.Is(spendErr, daemon.ErrBudgetExceeded) {
		for i := 0; i < 100; i++ {
			if errors.Is(d.Budget().CheckAllowed(cfg.App.OrgID, cfg.App.Name), daemon.ErrBudgetExceeded) {
				blockedCount++
			}
		}
	}
	hardStopPct := float64(blockedCount)

	passed := deployMs < 30000 &&
		coldStartMs < 300 &&
		hardStopPct == 100.0 &&
		dataLossBytes == 0 &&
		zeroDowntime

	return &EvalReport{
		DeployLatencyMs:      deployMs,
		DeployThresholdMs:    30000,
		ColdStartLatencyMs:   coldStartMs,
		ColdStartThresholdMs: 300,
		HardStopEnforcement:  hardStopPct,
		DataLossBytes:        dataLossBytes,
		ZeroDowntimeSwap:     zeroDowntime,
		Passed:               passed,
	}, nil
}

func runInit(args []string, stdout io.Writer) error {
	dir := "."
	force := false
	tmpl := "fastapi"
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--force":
			force = true
		case a == "--template" && i+1 < len(args):
			tmpl = args[i+1]
			i++
		case strings.HasPrefix(a, "--template="):
			tmpl = strings.TrimPrefix(a, "--template=")
		case !strings.HasPrefix(a, "-"):
			dir = a
		}
	}

	info, ok := templates.Lookup(tmpl)
	if !ok {
		names := make([]string, 0, len(templates.Catalog))
		for _, c := range templates.Catalog {
			names = append(names, c.Name)
		}
		return fmt.Errorf("unsupported template %q (expected one of: %s)", tmpl, strings.Join(names, ", "))
	}
	port := info.Port

	tomlPath := filepath.Join(dir, "smallcloud.toml")
	if !force {
		if _, err := os.Stat(tomlPath); err == nil {
			return fmt.Errorf("%s already exists (pass --force to overwrite)", tomlPath)
		}
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	appName := filepath.Base(absDir)
	if !config.IsValidSlug(appName) {
		appName = "smallcloud-app"
	}

	starter := fmt.Sprintf(`[app]
name = %q
org_id = "org-indie-default"
domain = "%s.smallcloud.dev"
port = %d
healthcheck = "/healthz"
runtime = "auto"

[resources]
cpu_millicores = 500
memory_mb = 256

[budget]
max_monthly_usd = 5.00
alert_at_pct = 80.0
hard_stop = true

[storage]
sqlite_path = "/data/app.db"
replica_url = "gs://smallcloud-replicas/org-indie-default/%s"
sync_ms = 1000
`, appName, appName, port, appName)

	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}

	// Scaffold the template's source files. The template's own
	// smallcloud.toml is skipped — init writes a personalized one below.
	// Without --force, existing files are left untouched.
	sub, err := templates.FS(info.Name)
	if err != nil {
		return err
	}
	scaffolded := []string{}
	err = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || p == "smallcloud.toml" {
			return nil
		}
		dst := filepath.Join(dir, filepath.FromSlash(p))
		if !force {
			if _, err := os.Stat(dst); err == nil {
				return nil
			}
		}
		data, err := fs.ReadFile(sub, p)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return err
		}
		scaffolded = append(scaffolded, filepath.ToSlash(p))
		return nil
	})
	if err != nil {
		return err
	}

	if err := os.WriteFile(tomlPath, []byte(starter), 0o600); err != nil {
		return err
	}
	return writeJSON(stdout, map[string]any{
		"initialized": tomlPath,
		"app_name":    appName,
		"template":    info.Name,
		"scaffolded":  scaffolded,
	})
}

// runTemplates lists the starter-template gallery.
func runTemplates(_ []string, stdout io.Writer) error {
	return writeJSON(stdout, map[string]any{"templates": templates.Catalog})
}

func runBudget(args []string, d *daemon.Daemon, client *DaemonClient, statePath string, stdout io.Writer) error {
	if len(args) > 0 && args[0] == "set" {
		args = args[1:]
	}
	dir := "."
	var newMax *float64
	switch len(args) {
	case 1:
		if v, err := strconv.ParseFloat(args[0], 64); err == nil {
			newMax = &v
		} else {
			dir = args[0]
		}
	case 2:
		dir = args[0]
		v, err := strconv.ParseFloat(args[1], 64)
		if err != nil {
			return fmt.Errorf("invalid max_monthly_usd %q: %w", args[1], err)
		}
		newMax = &v
	}

	cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
	if err != nil {
		return err
	}

	if client != nil {
		ctx := context.Background()
		if newMax != nil {
			st, err := client.SetMaxBudget(ctx, cfg.App.OrgID, cfg.App.Name, *newMax)
			if err != nil {
				return err
			}
			return writeJSON(stdout, st)
		}
		st, err := client.Status(ctx, cfg.App.OrgID, cfg.App.Name)
		if err != nil {
			return err
		}
		return writeJSON(stdout, st.Budget)
	}

	if newMax != nil {
		st, err := d.SetMaxBudget(cfg.App.OrgID, cfg.App.Name, *newMax)
		if err != nil {
			return err
		}
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		return writeJSON(stdout, st)
	}

	st, ok := d.Budget().State(cfg.App.OrgID, cfg.App.Name)
	if !ok {
		return fmt.Errorf("app %q not deployed yet for org %q", cfg.App.Name, cfg.App.OrgID)
	}
	return writeJSON(stdout, st)
}

func runMeter(args []string, d *daemon.Daemon, client *DaemonClient, statePath string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: smallcloud meter [dir] <delta_usd>")
	}
	dir := "."
	rawDelta := args[0]
	if len(args) >= 2 {
		dir = args[0]
		rawDelta = args[1]
	}
	deltaUSD, err := strconv.ParseFloat(rawDelta, 64)
	if err != nil {
		return fmt.Errorf("invalid delta_usd %q: %w", rawDelta, err)
	}

	cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
	if err != nil {
		return err
	}

	if client != nil {
		st, err := client.Meter(context.Background(), cfg.App.OrgID, cfg.App.Name, deltaUSD)
		if err != nil {
			return err
		}
		return writeJSON(stdout, st)
	}

	st, err := d.RecordSpend(cfg.App.OrgID, cfg.App.Name, deltaUSD)
	if err != nil {
		if errors.Is(err, daemon.ErrBudgetExceeded) {
			_ = d.SaveState(statePath)
			_ = writeJSON(stdout, st)
		}
		return err
	}
	if err := d.SaveState(statePath); err != nil {
		return err
	}
	return writeJSON(stdout, st)
}

// envKeyRe matches a plausible env var name — used to tell a directory
// argument from a key argument in `env unset`/`env reveal`.
var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// splitEnvArgs peels a leading directory argument off rest: the first arg
// counts as a dir when it can't be an env key (contains '/', '.', or
// isn't key-shaped). Bare words like "myapp" are treated as keys — write
// ./myapp or myapp/ for the directory form.
func splitEnvArgs(rest []string) (dir string, keys []string) {
	dir = "."
	if len(rest) > 0 && !envKeyRe.MatchString(rest[0]) {
		dir = rest[0]
		rest = rest[1:]
	}
	return dir, rest
}

// runEnv implements the Paper 16 `sc env` surface: names are listed
// masked, set/unset merge into persisted config and restart containers,
// and reveal goes through the audited reveal path.
func runEnv(args []string, d *daemon.Daemon, client *DaemonClient, statePath string, stdout io.Writer) error {
	usage := "usage: smallcloud env [dir] | env set [dir] K=V [K=V...] | env unset [dir] K [K...] | env reveal [dir] [K ...]"
	if len(args) == 0 {
		return errors.New(usage)
	}
	sub, rest := args[0], args[1:]
	dir := "."
	var set map[string]string
	var unset []string
	var revealFilter []string

	switch sub {
	case "set":
		if len(rest) > 0 && !strings.Contains(rest[0], "=") {
			dir, rest = rest[0], rest[1:]
		}
		set = make(map[string]string, len(rest))
		for _, kv := range rest {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				return fmt.Errorf("env assignments must be K=V, got %q", kv)
			}
			set[k] = v
		}
		if len(set) == 0 {
			return errors.New("env set requires at least one K=V")
		}
	case "unset":
		dir, unset = splitEnvArgs(rest)
		if len(unset) == 0 {
			return errors.New("env unset requires at least one key")
		}
	case "reveal":
		dir, revealFilter = splitEnvArgs(rest)
	default:
		// bare `env [dir]` lists names — the lone arg, if any, is the dir
		// (there are no key arguments in list mode).
		if len(rest) > 0 {
			return errors.New(usage)
		}
		if sub != "list" {
			dir = sub
		}
		sub = "list"
	}

	cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
	if err != nil {
		return err
	}
	orgID, appName := cfg.App.OrgID, cfg.App.Name

	switch sub {
	case "list":
		var names []string
		if client != nil {
			names, err = client.AppEnvKeys(context.Background(), orgID, appName)
		} else {
			var env map[string]string
			env, err = d.AppEnv(orgID, appName)
			if err == nil {
				names = make([]string, 0, len(env))
				for k := range env {
					names = append(names, k)
				}
				sort.Strings(names)
			}
		}
		if err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{
			"org_id": orgID, "app_name": appName, "env_keys": names,
		})

	case "set", "unset":
		var names []string
		if client != nil {
			names, err = client.UpdateAppEnv(context.Background(), orgID, appName, set, unset)
		} else {
			names, err = d.UpdateAppEnv(context.Background(), orgID, appName, set, unset)
			if err == nil {
				if serr := d.SaveState(statePath); serr != nil {
					return serr
				}
			}
		}
		if err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{
			"org_id": orgID, "app_name": appName, "env_keys": names,
		})

	case "reveal":
		var env map[string]string
		if client != nil {
			env, err = client.RevealAppEnv(context.Background(), orgID, appName)
		} else {
			env, err = d.AppEnv(orgID, appName)
			if err == nil {
				d.Audit().Record(daemon.AuditEvent{Type: "env_revealed", OrgID: orgID,
					AppName: appName, Detail: "keys=" + strings.Join(sortedKeys(env), ",")})
				if serr := d.SaveState(statePath); serr != nil {
					return serr
				}
			}
		}
		if err != nil {
			return err
		}
		if len(revealFilter) > 0 {
			filtered := make(map[string]string, len(revealFilter))
			for _, k := range revealFilter {
				if v, ok := env[k]; ok {
					filtered[k] = v
				}
			}
			env = filtered
		}
		return writeJSON(stdout, map[string]any{
			"org_id": orgID, "app_name": appName, "env": env,
		})
	}
	return errors.New(usage)
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func parsePositiveDurationEnv(name string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", name, raw, err)
	}
	if parsed <= 0 {
		return 0, fmt.Errorf("%s must be > 0, got %s", name, parsed)
	}
	return parsed, nil
}

func ServeWithContext(ctx context.Context, addr, stateDir string, stdout io.Writer) error {
	if addr == "" {
		addr = "127.0.0.1:7420"
	}
	rolloverInterval, err := parsePositiveDurationEnv("SMALLCLOUD_ROLLOVER_INTERVAL", time.Hour)
	if err != nil {
		return err
	}
	probeTimeout, err := parsePositiveDurationEnv("SMALLCLOUD_HEALTH_PROBE_TIMEOUT", 0)
	if err != nil {
		return err
	}
	workerTTL, err := parsePositiveDurationEnv("SMALLCLOUD_WORKER_TTL", 5*time.Minute)
	if err != nil {
		return err
	}
	d := daemon.NewDaemon(filepath.Join(stateDir, "cgroups"), filepath.Join(stateDir, "replicas"))
	d.SetServeContext(ctx)
	if caddyURL := strings.TrimSpace(os.Getenv("SMALLCLOUD_CADDY_ADMIN_URL")); caddyURL != "" {
		d.Router().SetApplier(daemon.HTTPAdminApplier{AdminURL: caddyURL})
	}
	if webhookURL := strings.TrimSpace(os.Getenv("SMALLCLOUD_WEBHOOK_URL")); webhookURL != "" {
		d.SetWebhookNotifier(&daemon.WebhookNotifier{
			URL:    webhookURL,
			Secret: os.Getenv("SMALLCLOUD_WEBHOOK_SECRET"),
		})
	}
	if strings.TrimSpace(os.Getenv("SMALLCLOUD_RUNTIME")) == "docker" {
		rt := &daemon.DockerRuntime{}
		if probeTimeout > 0 {
			rt.HealthProbeTimeout = probeTimeout
		}
		d.SetRuntime(rt)
	} else {
		fmt.Fprintln(os.Stderr, "warning: SMALLCLOUD_RUNTIME is not 'docker' — container runtime is noop; deploys will register routes but no containers will run")
	}
	statePath := filepath.Join(stateDir, "state.json")
	// The key must be installed before LoadState: sealed AppMeta.Env values
	// cannot be unsealed without it, and LoadState hard-fails on them.
	if key := strings.TrimSpace(os.Getenv("SMALLCLOUD_STATE_KEY")); key != "" {
		d.SetStateKey(key)
	}
	if err := d.LoadState(statePath); err != nil {
		return err
	}
	var maxUpload int64
	if raw := strings.TrimSpace(os.Getenv("SMALLCLOUD_MAX_UPLOAD_BYTES")); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v > 0 {
			maxUpload = v
		}
	}
	d.SetStateDir(stateDir, maxUpload)
	// Optional EdgeGate egress: apps receive SMALLCLOUD_EGRESS_* env vars
	// pointing at the gateway; upstream secrets never enter the container.
	// Fail closed — enabling without addr/token would silently run apps
	// with direct egress while operators believe the boundary is up.
	if strings.EqualFold(strings.TrimSpace(os.Getenv("SMALLCLOUD_EGRESS")), "edgegate") {
		eAddr := strings.TrimRight(strings.TrimSpace(os.Getenv("SMALLCLOUD_EGRESS_ADDR")), "/")
		eToken := strings.TrimSpace(os.Getenv("SMALLCLOUD_EGRESS_TOKEN"))
		if eAddr == "" || eToken == "" {
			return errors.New("SMALLCLOUD_EGRESS=edgegate requires SMALLCLOUD_EGRESS_ADDR and SMALLCLOUD_EGRESS_TOKEN")
		}
		d.SetEgress(eAddr, eToken)
	}
	// forward_auth targets the daemon's own listener for private-app
	// gating. Wildcard binds need loopback; a specific host must be used
	// as-is or the gate would probe an address nothing listens on. The
	// scheme is resolved once SMALLCLOUD_TLS_* is read below.
	gateAddr := ""
	if host, port, err := net.SplitHostPort(addr); err == nil {
		if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
			host = "127.0.0.1"
		}
		gateAddr = net.JoinHostPort(host, port)
	}

	// Boot reconcile: restart containers that died while the daemon was
	// down (--rm, no restart policy). Background — docker builds can take
	// minutes on a large fleet and must not block the listener.
	go d.ReconcileContainers(context.Background())
	go d.ReconcileReplicas()
	if d.CloudLinkState() != nil {
		go d.StartTunnel(ctx)
	}

	// Daemon-owned metering: runtime-hours aggregation is the spend signal
	// — caller-supplied delta_usd is only a manual adjustment (EXP-G).
	// EXP-G2: per-site Caddy access logs add request/egress metering when
	// SMALLCLOUD_CADDY_ACCESS_LOG_DIR is set.
	if logDir := strings.TrimSpace(os.Getenv("SMALLCLOUD_CADDY_ACCESS_LOG_DIR")); logDir != "" {
		if err := d.EnableRequestMetering(logDir); err != nil {
			return fmt.Errorf("enable request metering: %w", err)
		}
	}
	go d.StartMetering(ctx)
	go d.StartPreviewReaper(ctx, 0)

	// Scheduled failover drills (MOAT-TRUST-04): opt-in via
	// SMALLCLOUD_DRILL_INTERVAL. Drills briefly stop app containers —
	// a malformed interval fails startup rather than silently disabling
	// the schedule.
	drillInterval, err := daemon.DrillScheduleFromEnv()
	if err != nil {
		return err
	}
	d.StartDrillScheduler(ctx, drillInterval)

	// Periodic WAL sync (TRUST-04): keeps local snapshots fresh so drill
	// RPO bounds are measurable between deploys — without it a promoted
	// or long-lived app reports rpo_bound_ms=-1 forever.
	walSyncInterval, err := daemon.WALSyncIntervalFromEnv()
	if err != nil {
		return err
	}
	d.StartWALSyncScheduler(ctx, walSyncInterval)

	token := strings.TrimSpace(os.Getenv("SMALLCLOUD_API_TOKEN"))
	if token == "" {
		host, _, splitErr := net.SplitHostPort(addr)
		if splitErr != nil {
			return fmt.Errorf("parse bind addr %q: %w", addr, splitErr)
		}
		if host != "127.0.0.1" && host != "::1" && host != "localhost" {
			return fmt.Errorf("refusing non-loopback bind %q without SMALLCLOUD_API_TOKEN: set a token (any string) or bind loopback", addr)
		}
		generated, err := generateAPIToken()
		if err != nil {
			return fmt.Errorf("generate api token: %w", err)
		}
		token = generated
		fmt.Fprintf(os.Stderr, "generated SMALLCLOUD_API_TOKEN=%s — set it in your environment to reuse\n", generated)
	}

	// TLS termination (EXP-B): bearer tokens and [env] secrets shouldn't
	// travel cleartext. A non-loopback bind with a token but no TLS gets a
	// loud warning — operators may terminate TLS upstream.
	tlsCert := strings.TrimSpace(os.Getenv("SMALLCLOUD_TLS_CERT"))
	tlsKey := strings.TrimSpace(os.Getenv("SMALLCLOUD_TLS_KEY"))
	if (tlsCert == "") != (tlsKey == "") {
		return errors.New("SMALLCLOUD_TLS_CERT and SMALLCLOUD_TLS_KEY must be set together")
	}
	host, _, _ := net.SplitHostPort(addr)
	if tlsCert == "" && host != "127.0.0.1" && host != "::1" && host != "localhost" {
		fmt.Fprintln(os.Stderr, "warning: non-loopback bind without TLS — credentials and secrets travel cleartext; set SMALLCLOUD_TLS_CERT/SMALLCLOUD_TLS_KEY or terminate TLS upstream")
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %q: %w", addr, err)
	}
	scheme := "http"
	if tlsCert != "" {
		scheme = "https"
	}
	if gateAddr != "" {
		if scheme == "https" {
			// TLS listener — forward_auth must dial https or the gate
			// probe hits a plaintext port that doesn't exist.
			d.GateAddr("https://" + gateAddr)
		} else {
			d.GateAddr(gateAddr)
		}
	}
	_ = writeJSON(stdout, map[string]string{"listening": ln.Addr().String(), "state": statePath, "scheme": scheme})

	d.SetMCPHandler(newMCPHandler(d, token))

	handler := d.HandlerWithAuth(token)
	accessLogEnv := strings.ToLower(strings.TrimSpace(os.Getenv("SMALLCLOUD_ACCESS_LOG")))
	if accessLogEnv != "0" && accessLogEnv != "false" {
		handler = daemon.StructuredAccessLogMiddleware(slog.New(slog.NewJSONHandler(os.Stderr, nil)))(handler)
	}

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	rollCtx, rollCancel := context.WithCancel(ctx)
	defer rollCancel()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(rolloverInterval)
		defer ticker.Stop()
		for {
			select {
			case <-rollCtx.Done():
				return
			case <-ticker.C:
				now := time.Now().UTC()
				rolled := d.RolloverAll(now)
				pruned := d.WorkerPool().PruneStale(workerTTL, now)
				if rolled > 0 || pruned > 0 {
					_ = d.SaveState(statePath)
				}
			}
		}
	}()

	errCh := make(chan error, 1)
	go func() {
		var serveErr error
		if tlsCert != "" {
			serveErr = srv.ServeTLS(ln, tlsCert, tlsKey)
		} else {
			serveErr = srv.Serve(ln)
		}
		if err := serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		rollCancel()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		wg.Wait()
		d.ShutdownLitestream()
		_, _ = d.SyncAllWAL()
		// Drain pending metered spend before the final state write —
		// StartMetering's own ctx flush races this SaveState.
		d.FlushMetering()
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		return <-errCh
	case err := <-errCh:
		rollCancel()
		wg.Wait()
		d.FlushMetering()
		if saveErr := d.SaveState(statePath); saveErr != nil && err == nil {
			return saveErr
		}
		return err
	}
}

func Run(args []string, stateDir string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: smallcloud <init|doctor|package|deploy|rollback|status|budget|org-quota|meter|rollover|list|destroy|events|logs|canary|canary-reconcile|previews|preview-delete|bind|unbind|bindings|alerts|alert-add|alert-del|alert-channel|alert-channel-set|alert-channel-del|drill|restore|token|cloud|prune|verify-snapshot|backup|restore-bundle|export|nodes|serve|open|costs|config|completion|version|eval> [args]")
	}

	cmd := args[0]
	if cmd == "version" || cmd == "--version" {
		return writeJSON(stdout, map[string]string{"version": Version})
	}
	if cmd == "init" {
		return runInit(args[1:], stdout)
	}
	if cmd == "templates" {
		return runTemplates(args[1:], stdout)
	}
	if cmd == "open" {
		return runOpen(args[1:], stdout)
	}
	if cmd == "config" {
		return runConfig(args[1:], stdout)
	}
	if cmd == "completion" {
		return runCompletion(args[1:], stdout)
	}
	if cmd == "doctor" {
		dir := "."
		live := false
		var caddyURL, daemonURL string
		for i := 1; i < len(args); i++ {
			a := args[i]
			switch {
			case a == "--live":
				live = true
			case a == "--caddy" && i+1 < len(args):
				caddyURL = args[i+1]
				i++
			case strings.HasPrefix(a, "--caddy="):
				caddyURL = strings.TrimPrefix(a, "--caddy=")
			case a == "--daemon" && i+1 < len(args):
				daemonURL = args[i+1]
				i++
			case strings.HasPrefix(a, "--daemon="):
				daemonURL = strings.TrimPrefix(a, "--daemon=")
			case !strings.HasPrefix(a, "-"):
				dir = a
			}
		}
		var report *DoctorReport
		var err error
		if live {
			if caddyURL == "" {
				caddyURL = strings.TrimSpace(os.Getenv("SMALLCLOUD_CADDY_ADMIN_URL"))
			}
			if daemonURL == "" {
				daemonURL = strings.TrimSpace(os.Getenv("SMALLCLOUD_DAEMON_URL"))
			}
			report, err = RunDoctorLive(dir, stateDir, caddyURL, daemonURL)
		} else {
			report, err = RunDoctor(dir, stateDir)
		}
		if err != nil {
			return err
		}
		if err := writeJSON(stdout, report); err != nil {
			return err
		}
		if !report.Passed {
			return errors.New("doctor found failing preflight checks")
		}
		return nil
	}
	if cmd == "serve" {
		addr := "127.0.0.1:7420"
		for i := 1; i < len(args); i++ {
			if args[i] == "--addr" && i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return ServeWithContext(ctx, addr, stateDir, stdout)
	}

	var d *daemon.Daemon
	var client *DaemonClient
	statePath := filepath.Join(stateDir, "state.json")
	if daemonURL := strings.TrimSpace(os.Getenv("SMALLCLOUD_DAEMON_URL")); daemonURL != "" && (cmd == "deploy" || cmd == "rollback" || cmd == "status" || cmd == "budget" || cmd == "org-quota" || cmd == "meter" || cmd == "rollover" || cmd == "list" || cmd == "ps" || cmd == "destroy" || cmd == "events" || cmd == "logs" || cmd == "canary" || cmd == "canary-reconcile" || cmd == "prune" || cmd == "backup" || cmd == "restore-bundle" || cmd == "export" || cmd == "nodes" || cmd == "costs" || cmd == "bind" || cmd == "unbind" || cmd == "bindings" || cmd == "previews" || cmd == "preview-delete" || cmd == "token" || cmd == "drill" || cmd == "restore" || cmd == "cloud" || cmd == "alerts" || cmd == "alert-add" || cmd == "alert-del" || cmd == "alert-channel" || cmd == "alert-channel-set" || cmd == "alert-channel-del" || cmd == "env") {
		client = NewDaemonClient(daemonURL, os.Getenv("SMALLCLOUD_API_TOKEN"))
	} else {
		d = daemon.NewDaemon(filepath.Join(stateDir, "cgroups"), filepath.Join(stateDir, "replicas"))
		if cmd != "eval" {
			// Install the state key before LoadState so sealed env values
			// can be unsealed (LoadState fails on them when the key is unset).
			if key := strings.TrimSpace(os.Getenv("SMALLCLOUD_STATE_KEY")); key != "" {
				d.SetStateKey(key)
			}
			if err := d.LoadState(statePath); err != nil {
				return err
			}
		}
		d.SetStateDir(stateDir, 0)
	}

	switch cmd {
	case "mcp":
		// Stdio MCP adapter over the remote daemon API (EXP-A). The
		// streamable-HTTP transport is the /mcp route on the daemon
		// listener, mounted by serve mode.
		daemonURL := strings.TrimSpace(os.Getenv("SMALLCLOUD_DAEMON_URL"))
		if daemonURL == "" {
			return errors.New("mcp requires SMALLCLOUD_DAEMON_URL — the agent surface adapts the remote daemon API")
		}
		return agent.Serve(context.Background(), NewDaemonClient(daemonURL, os.Getenv("SMALLCLOUD_API_TOKEN")))

	case "manifest":
		return writeJSON(stdout, map[string]any{
			"schema":       agent.SchemaVersion,
			"capabilities": agent.Registry,
		})

	case "package":
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		manifest, err := PackageApp(dir)
		if err != nil {
			return err
		}
		return writeJSON(stdout, manifest)

	case "deploy":
		dir := "."
		rel := "v1.0.0"
		preview := false
		cloud := false
		dirSet := false
		positional := args[1:]
		for i := 0; i < len(positional); i++ {
			switch positional[i] {
			case "--preview":
				preview = true
			case "--cloud":
				cloud = true
			default:
				if !dirSet {
					dir = positional[i]
					dirSet = true
				} else {
					rel = positional[i]
				}
			}
		}
		stage("package")
		manifest, err := PackageApp(dir)
		if err != nil {
			return err
		}
		if envPath, err := writeEnvExample(dir, manifest.Config.Env); err != nil {
			return err
		} else if envPath != "" {
			stage("env-example " + envPath)
		}
		stage(fmt.Sprintf("release %s", rel))
		srcTar, err := tarAppDir(dir)
		if err != nil {
			return err
		}
		uploaded := func() (string, error) {
			if client != nil {
				ref, _, err := client.UploadSource(context.Background(), manifest.Config.App.OrgID, manifest.Config.App.Name, "", srcTar)
				return ref, err
			}
			d.SetStateDir(stateDir, 0)
			ref, _, err := d.Sources().StageUpload(manifest.Config.App.OrgID, manifest.Config.App.Name, "", srcTar)
			return ref, err
		}
		if cloud {
			if preview {
				res, err := cloudPreview(context.Background(), manifest.Config, daemon.PreviewRequest{
					OrgID:     manifest.Config.App.OrgID,
					AppName:   manifest.Config.App.Name,
					ReleaseID: rel,
					Config:    manifest.Config,
				}, srcTar)
				if err != nil {
					return err
				}
				stage("done")
				return writeJSON(stdout, res)
			}
			res, err := cloudDeploy(context.Background(), manifest.Config, rel, srcTar)
			if err != nil {
				return err
			}
			stage("done")
			return writeJSON(stdout, res)
		}
		if preview {
			ref, err := uploaded()
			if err != nil {
				return err
			}
			preq := daemon.PreviewRequest{
				OrgID:     manifest.Config.App.OrgID,
				AppName:   manifest.Config.App.Name,
				ReleaseID: rel,
				SourceRef: ref,
				Config:    manifest.Config,
			}
			if client != nil {
				res, err := client.DeployPreview(context.Background(), preq)
				if err != nil {
					return err
				}
				stage("done")
				return writeJSON(stdout, res)
			}
			res, err := d.DeployPreview(preq, time.Now().UTC())
			if err != nil {
				return err
			}
			stage("save-state")
			if err := d.SaveState(statePath); err != nil {
				return err
			}
			stage("done")
			return writeJSON(stdout, res)
		}
		if client != nil {
			ref, err := uploaded()
			if err != nil {
				return err
			}
			res, err := client.DeployWithSource(context.Background(), manifest.Config, rel, ref)
			if err != nil {
				return err
			}
			stage("done")
			return writeJSON(stdout, res)
		}
		ref, err := uploaded()
		if err != nil {
			return err
		}
		res, err := d.DeployWithSource(manifest.Config, rel, ref)
		if err != nil {
			return err
		}
		stage("save-state")
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		stage("done")
		return writeJSON(stdout, res)

	case "previews":
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		if client != nil {
			out, err := client.ListPreviews(context.Background(), cfg.App.OrgID, cfg.App.Name)
			if err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"previews": out})
		}
		return writeJSON(stdout, map[string]any{"previews": d.ListPreviews(cfg.App.OrgID, cfg.App.Name)})

	case "preview-delete":
		if len(args) < 3 {
			return errors.New("usage: smallcloud preview-delete <dir> <preview-id>")
		}
		cfg, err := config.LoadFile(filepath.Join(args[1], "smallcloud.toml"))
		if err != nil {
			return err
		}
		pid := args[2]
		if client != nil {
			if err := client.DeletePreview(context.Background(), cfg.App.OrgID, cfg.App.Name, pid); err != nil {
				return err
			}
			stage("done")
			return writeJSON(stdout, map[string]any{"deleted": pid})
		}
		if err := d.DeletePreview(cfg.App.OrgID, cfg.App.Name, pid); err != nil {
			return err
		}
		stage("save-state")
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		stage("done")
		return writeJSON(stdout, map[string]any{"deleted": pid})

	case "cloud":
		// smallcloud cloud link <cp-url> <code> [label]
		// smallcloud cloud unlink | cloud status
		if len(args) < 2 {
			return errors.New("usage: smallcloud cloud link <cp-url> <code> [label] | unlink | status")
		}
		switch args[1] {
		case "link":
			if len(args) < 4 {
				return errors.New("usage: smallcloud cloud link <cp-url> <code> [label]")
			}
			label := ""
			if len(args) > 4 {
				label = args[4]
			}
			if client != nil {
				// Remote: the running daemon registers and starts its
				// tunnel immediately — no restart needed.
				out, err := client.CloudLink(context.Background(), args[2], args[3], label)
				if err != nil {
					return err
				}
				return writeJSON(stdout, out)
			}
			link, err := d.CloudRegister(context.Background(), args[2], args[3], label)
			if err != nil {
				return err
			}
			if err := d.SaveState(statePath); err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"linked": true, "daemon_id": link.DaemonID, "cp_url": link.CPURL})
		case "unlink":
			if client != nil {
				if err := client.CloudUnlink(context.Background()); err != nil {
					return err
				}
				return writeJSON(stdout, map[string]any{"linked": false})
			}
			d.CloudUnlink()
			if err := d.SaveState(statePath); err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"linked": false})
		case "status":
			if client != nil {
				out, err := client.CloudLinkStatus(context.Background())
				if err != nil {
					return err
				}
				return writeJSON(stdout, out)
			}
			link := d.CloudLinkState()
			return writeJSON(stdout, map[string]any{"link": link})
		}
		return fmt.Errorf("unknown cloud subcommand %q", args[1])

	case "token":
		// smallcloud token create <label> [org_scope] [app_scope]
		// smallcloud token list | token revoke <id>
		if len(args) < 2 {
			return errors.New("usage: smallcloud token create <label> [org] [app] | list | revoke <id>")
		}
		switch args[1] {
		case "create":
			if len(args) < 3 {
				return errors.New("usage: smallcloud token create <label> [org] [app]")
			}
			orgScope, appScope := "", ""
			if len(args) > 3 {
				orgScope = args[3]
			}
			if len(args) > 4 {
				appScope = args[4]
			}
			if client != nil {
				secret, rec, err := client.MintToken(context.Background(), args[2], orgScope, appScope)
				if err != nil {
					return err
				}
				return writeJSON(stdout, map[string]any{"token": secret, "record": rec})
			}
			rec, secret, err := d.MintToken(args[2], orgScope, appScope)
			if err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"token": secret, "record": rec})
		case "list":
			if client != nil {
				out, err := client.ListTokens(context.Background())
				if err != nil {
					return err
				}
				return writeJSON(stdout, map[string]any{"tokens": out})
			}
			return writeJSON(stdout, map[string]any{"tokens": d.ListTokens()})
		case "revoke":
			if len(args) < 3 {
				return errors.New("usage: smallcloud token revoke <id>")
			}
			if client != nil {
				if err := client.RevokeToken(context.Background(), args[2]); err != nil {
					return err
				}
				return writeJSON(stdout, map[string]any{"revoked": args[2]})
			}
			if err := d.RevokeToken(args[2]); err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"revoked": args[2]})
		}
		return fmt.Errorf("unknown token subcommand %q", args[1])

	case "drill":
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		if client != nil {
			out, err := client.Drill(context.Background(), cfg.App.OrgID, cfg.App.Name)
			if err != nil {
				return err
			}
			return writeJSON(stdout, out)
		}
		out, err := d.Drill(context.Background(), cfg.App.OrgID, cfg.App.Name)
		if err != nil {
			return err
		}
		return writeJSON(stdout, out)

	case "restore":
		// smallcloud restore [dir] — roll the app's SQLite file back to
		// the latest verified replica and restart its containers.
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		if client != nil {
			out, err := client.RestoreSnapshot(context.Background(), cfg.App.OrgID, cfg.App.Name)
			if err != nil {
				return err
			}
			return writeJSON(stdout, out)
		}
		out, err := d.RestoreSnapshot(context.Background(), cfg.App.OrgID, cfg.App.Name)
		if err != nil {
			return err
		}
		return writeJSON(stdout, out)

	case "bind":
		// smallcloud bind <owner/repo> <dir> [branch]
		if len(args) < 3 {
			return errors.New("usage: smallcloud bind <owner/repo> <dir> [branch]")
		}
		cfg, err := config.LoadFile(filepath.Join(args[2], "smallcloud.toml"))
		if err != nil {
			return err
		}
		branch := ""
		if len(args) > 3 {
			branch = args[3]
		}
		b := daemon.RepoBinding{Repo: args[1], OrgID: cfg.App.OrgID, AppName: cfg.App.Name, Branch: branch}
		if client != nil {
			out, err := client.PutBinding(context.Background(), b)
			if err != nil {
				return err
			}
			return writeJSON(stdout, out)
		}
		out, err := d.AddBinding(b.Repo, b.OrgID, b.AppName, b.Branch)
		if err != nil {
			return err
		}
		return writeJSON(stdout, out)

	case "unbind":
		if len(args) < 2 {
			return errors.New("usage: smallcloud unbind <owner/repo>")
		}
		if client != nil {
			// Resolve the binding's org so scoped tokens pass ownership proof;
			// admin tokens may pass "" and delete unscoped.
			orgID := ""
			if bindings, err := client.ListBindings(context.Background()); err == nil {
				for _, b := range bindings {
					if strings.EqualFold(b.Repo, args[1]) {
						orgID = b.OrgID
						break
					}
				}
			}
			if err := client.DeleteBinding(context.Background(), args[1], orgID); err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"deleted": args[1]})
		}
		if err := d.RemoveBinding(args[1]); err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{"deleted": args[1]})

	case "bindings":
		if client != nil {
			out, err := client.ListBindings(context.Background())
			if err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"bindings": out})
		}
		return writeJSON(stdout, map[string]any{"bindings": d.ListBindings()})

	case "alerts":
		// smallcloud alerts <dir> — list the org's alert rules w/ live state.
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		if client != nil {
			out, err := client.ListAlerts(context.Background(), cfg.App.OrgID)
			if err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"alerts": out})
		}
		return writeJSON(stdout, map[string]any{"alerts": d.ListAlertRules(cfg.App.OrgID)})

	case "alert-add":
		// smallcloud alert-add <dir> <metric> <op> <threshold> [app] [severity]
		if len(args) < 5 {
			return errors.New("usage: smallcloud alert-add <dir> <metric> <op> <threshold> [app] [severity]")
		}
		dir, metric, op := args[1], args[2], args[3]
		threshold, err := strconv.ParseFloat(args[4], 64)
		if err != nil {
			return fmt.Errorf("threshold: %w", err)
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		rule := daemon.AlertRule{
			OrgID: cfg.App.OrgID, Metric: metric, Op: op, Threshold: threshold,
			Severity: "warning", Enabled: true,
		}
		if len(args) > 5 {
			rule.AppName = args[5]
		}
		if len(args) > 6 {
			rule.Severity = args[6]
		}
		if client != nil {
			out, err := client.PutAlert(context.Background(), rule)
			if err != nil {
				return err
			}
			return writeJSON(stdout, out)
		}
		out, err := d.PutAlertRule(&rule)
		if err != nil {
			return err
		}
		stage("save-state")
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		stage("done")
		return writeJSON(stdout, out)

	case "alert-del":
		// smallcloud alert-del <dir> <rule-id>
		if len(args) < 3 {
			return errors.New("usage: smallcloud alert-del <dir> <rule-id>")
		}
		cfg, err := config.LoadFile(filepath.Join(args[1], "smallcloud.toml"))
		if err != nil {
			return err
		}
		if client != nil {
			if err := client.DeleteAlert(context.Background(), cfg.App.OrgID, args[2]); err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"deleted": args[2]})
		}
		if err := d.DeleteAlertRule(cfg.App.OrgID, args[2]); err != nil {
			return err
		}
		stage("save-state")
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		stage("done")
		return writeJSON(stdout, map[string]any{"deleted": args[2]})

	case "alert-channel":
		// smallcloud alert-channel <dir> — show the org's webhook channel.
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		if client != nil {
			out, err := client.GetAlertChannel(context.Background(), cfg.App.OrgID)
			if err != nil {
				return err
			}
			return writeJSON(stdout, out)
		}
		ch, ok := d.PublicAlertChannel(cfg.App.OrgID)
		if !ok {
			return errors.New("no alert channel configured for org " + cfg.App.OrgID)
		}
		return writeJSON(stdout, ch)

	case "alert-channel-set":
		// smallcloud alert-channel-set <dir> <url|email:addr> [secret]
		if len(args) < 3 {
			return errors.New("usage: smallcloud alert-channel-set <dir> <url|email:addr> [secret]")
		}
		cfg, err := config.LoadFile(filepath.Join(args[1], "smallcloud.toml"))
		if err != nil {
			return err
		}
		secret := ""
		if len(args) > 3 {
			secret = args[3]
		}
		ch := daemon.AlertChannel{URL: args[2], Secret: secret}
		if strings.HasPrefix(args[2], "email:") {
			ch = daemon.AlertChannel{Kind: "email", Email: strings.TrimPrefix(args[2], "email:")}
		}
		if client != nil {
			out, err := client.PutAlertChannel(context.Background(), cfg.App.OrgID, ch)
			if err != nil {
				return err
			}
			return writeJSON(stdout, out)
		}
		if err := d.SetAlertChannel(cfg.App.OrgID, ch); err != nil {
			return err
		}
		stage("save-state")
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		stage("done")
		pub, _ := d.PublicAlertChannel(cfg.App.OrgID)
		return writeJSON(stdout, pub)

	case "alert-channel-del":
		// smallcloud alert-channel-del <dir>
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		if client != nil {
			if err := client.DeleteAlertChannel(context.Background(), cfg.App.OrgID); err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"deleted": cfg.App.OrgID})
		}
		if err := d.DeleteAlertChannel(cfg.App.OrgID); err != nil {
			return err
		}
		stage("save-state")
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		stage("done")
		return writeJSON(stdout, map[string]any{"deleted": cfg.App.OrgID})

	case "rollback":
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		manifest, err := PackageApp(dir)
		if err != nil {
			return err
		}
		if client != nil {
			rolled, err := client.Rollback(context.Background(), manifest.Config.App.OrgID, manifest.Config.App.Name)
			if err != nil {
				return err
			}
			return writeJSON(stdout, rolled)
		}
		rolled, err := d.Rollback(manifest.Config.App.OrgID, manifest.Config.App.Name)
		if err != nil {
			return err
		}
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		return writeJSON(stdout, rolled)

	case "promote":
		// Blue/green has no separate commit step — promotion IS the
		// active↔standby swap with canary drained, identical mechanics to
		// rollback. Same call, promote-framed output (Paper 16).
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		manifest, err := PackageApp(dir)
		if err != nil {
			return err
		}
		if client != nil {
			route, err := client.Rollback(context.Background(), manifest.Config.App.OrgID, manifest.Config.App.Name)
			if err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"action": "promote", "route": route})
		}
		route, err := d.Rollback(manifest.Config.App.OrgID, manifest.Config.App.Name)
		if err != nil {
			return err
		}
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{"action": "promote", "route": route})

	case "releases":
		// Paper 16 `sc releases` — traffic split per release plus history.
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		var st daemon.AppStatus
		if client != nil {
			st, err = client.Status(context.Background(), cfg.App.OrgID, cfg.App.Name)
		} else {
			st, err = d.Status(cfg.App.OrgID, cfg.App.Name)
		}
		if err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{
			"org_id":     cfg.App.OrgID,
			"app_name":   cfg.App.Name,
			"active":     map[string]any{"release_id": st.Route.ActiveReleaseID, "color": st.Route.ActiveColor, "upstream": st.Route.ActiveUpstream},
			"standby":    map[string]any{"release_id": st.Route.StandbyReleaseID, "color": st.Route.StandbyColor, "upstream": st.Route.StandbyUpstream},
			"canary_pct": st.Route.CanaryWeight,
			"halted":     st.Route.Halted,
			"history":    st.Route.History,
			"usage":      st.Usage,
		})

	case "status":
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		if client != nil {
			st, err := client.Status(context.Background(), cfg.App.OrgID, cfg.App.Name)
			if err != nil {
				return err
			}
			return writeJSON(stdout, st)
		}
		st, err := d.Status(cfg.App.OrgID, cfg.App.Name)
		if err != nil {
			return err
		}
		return writeJSON(stdout, st)

	case "budget":
		return runBudget(args[1:], d, client, statePath, stdout)

	case "org-quota":
		if len(args) < 2 {
			return errors.New("usage: smallcloud org-quota <org_id> [max_monthly_usd]")
		}
		orgID := args[1]
		if len(args) >= 3 {
			maxMonthlyUSD, err := strconv.ParseFloat(args[2], 64)
			if err != nil {
				return fmt.Errorf("invalid max_monthly_usd %q: %w", args[2], err)
			}
			if client != nil {
				summary, err := client.SetOrgQuota(context.Background(), orgID, maxMonthlyUSD)
				if err != nil {
					return err
				}
				return writeJSON(stdout, summary)
			}
			if err := d.Budget().SetOrgQuota(orgID, maxMonthlyUSD); err != nil {
				return err
			}
			if err := d.SaveState(statePath); err != nil {
				return err
			}
			return writeJSON(stdout, d.Budget().OrgSummary(orgID))
		}
		if client != nil {
			summary, err := client.OrgSummary(context.Background(), orgID)
			if err != nil {
				return err
			}
			return writeJSON(stdout, summary)
		}
		return writeJSON(stdout, d.Budget().OrgSummary(orgID))

	case "meter":
		return runMeter(args[1:], d, client, statePath, stdout)

	case "rollover":
		ts := time.Now().UTC()
		force := false
		var tsArg string
		for _, a := range args[1:] {
			if a == "--force" {
				force = true
				continue
			}
			tsArg = a
		}
		if tsArg != "" {
			parsed, err := time.Parse(time.RFC3339, tsArg)
			if err != nil {
				return fmt.Errorf("invalid RFC3339 timestamp %q: %w", tsArg, err)
			}
			ts = parsed.UTC()
		}
		if client != nil {
			n, err := client.Rollover(context.Background(), ts, force)
			if err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"rolled_over": n, "timestamp": ts})
		}
		n := d.RolloverAll(ts)
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{"rolled_over": n, "timestamp": ts})

	case "list", "ps":
		if client != nil {
			apps, err := client.ListApps(context.Background())
			if err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"apps": apps})
		}
		return writeJSON(stdout, map[string]any{"apps": d.ListApps()})

	case "costs":
		if client != nil {
			apps, err := client.ListApps(context.Background())
			if err != nil {
				return err
			}
			return runCosts(apps, stdout)
		}
		return runCosts(d.ListApps(), stdout)

	case "destroy":
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		if client != nil {
			if err := client.DeleteApp(context.Background(), cfg.App.OrgID, cfg.App.Name); err != nil {
				return err
			}
		} else {
			if err := d.DeleteApp(cfg.App.OrgID, cfg.App.Name); err != nil {
				return err
			}
			if err := d.SaveState(statePath); err != nil {
				return err
			}
		}
		return writeJSON(stdout, map[string]any{
			"deleted":  true,
			"org_id":   cfg.App.OrgID,
			"app_name": cfg.App.Name,
		})

	case "events":
		var orgID, appName string
		if len(args) > 1 {
			cfg, err := config.LoadFile(filepath.Join(args[1], "smallcloud.toml"))
			if err != nil {
				return err
			}
			orgID = cfg.App.OrgID
			appName = cfg.App.Name
		}
		if client != nil {
			events, err := client.Events(context.Background(), orgID, appName, 50)
			if err != nil {
				return err
			}
			return writeJSON(stdout, map[string]any{"events": events})
		}
		return writeJSON(stdout, map[string]any{"events": d.Audit().List(orgID, appName, 50)})

	case "env":
		return runEnv(args[1:], d, client, statePath, stdout)

	case "logs":
		errorsOnly := false
		follow := false
		pos := args[:0]
		for _, a := range args {
			switch a {
			case "--errors":
				errorsOnly = true
			case "-f", "--follow":
				follow = true
			default:
				pos = append(pos, a)
			}
		}
		args = pos
		args = pos
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		releaseID := ""
		if len(args) > 2 {
			releaseID = args[2]
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		fetchLogs := func() (string, error) {
			if client != nil {
				ctx := context.Background()
				if releaseID == "" {
					st, err := client.Status(ctx, cfg.App.OrgID, cfg.App.Name)
					if err != nil {
						return "", err
					}
					releaseID = st.Route.ActiveReleaseID
				}
				return client.Logs(ctx, cfg.App.OrgID, cfg.App.Name, releaseID, 200)
			}
			if releaseID == "" {
				st, err := d.Status(cfg.App.OrgID, cfg.App.Name)
				if err != nil {
					return "", err
				}
				releaseID = st.Route.ActiveReleaseID
			}
			return d.Runtime().Logs(context.Background(), cfg.App.OrgID, cfg.App.Name, releaseID, 200)
		}

		if follow {
			// sc logs -f (Paper 16): stream new lines as they appear. The
			// daemon returns a tail window, so dedupe by line count — a
			// shrinking window (rotation) resets without re-emitting.
			seen := -1
			for {
				logs, err := fetchLogs()
				if err != nil {
					return err
				}
				if errorsOnly {
					logs = agent.FilterErrorLines(logs)
				}
				lines := strings.Split(strings.TrimRight(logs, "\n"), "\n")
				if len(lines) == 1 && lines[0] == "" {
					lines = nil
				}
				if seen < 0 {
					// Initial window — print history like `tail -f` does.
					for _, ln := range lines {
						fmt.Fprintln(stdout, ln)
					}
					seen = len(lines)
				} else if len(lines) < seen {
					seen = len(lines) // window shifted — don't re-emit
				} else if len(lines) > seen {
					for _, ln := range lines[seen:] {
						fmt.Fprintln(stdout, ln)
					}
					seen = len(lines)
				}
				time.Sleep(2 * time.Second)
			}
		}

		logs, err := fetchLogs()
		if err != nil {
			return err
		}
		if errorsOnly {
			logs = agent.FilterErrorLines(logs)
		}
		return writeJSON(stdout, map[string]string{
			"org_id":     cfg.App.OrgID,
			"app_name":   cfg.App.Name,
			"release_id": releaseID,
			"logs":       logs,
		})

	case "canary":
		if len(args) < 2 {
			return errors.New("usage: smallcloud canary [dir] <standby_pct>")
		}
		dir := "."
		rawPct := args[1]
		if len(args) >= 3 {
			dir = args[1]
			rawPct = args[2]
		}
		pct, err := strconv.Atoi(rawPct)
		if err != nil {
			return fmt.Errorf("invalid standby_pct %q: %w", rawPct, err)
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		if client != nil {
			route, err := client.SetCanaryWeight(context.Background(), cfg.App.OrgID, cfg.App.Name, pct)
			if err != nil {
				return err
			}
			return writeJSON(stdout, route)
		}
		route, err := d.Router().SetCanaryWeight(cfg.App.OrgID, cfg.App.Name, pct)
		if err != nil {
			return err
		}
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		return writeJSON(stdout, route)

	case "canary-reconcile":
		dir := "."
		timeoutMs := 2000
		switch len(args) {
		case 2:
			if v, err := strconv.Atoi(args[1]); err == nil {
				timeoutMs = v
			} else {
				dir = args[1]
			}
		default:
			if len(args) >= 3 {
				dir = args[1]
				v, err := strconv.Atoi(args[2])
				if err != nil {
					return fmt.Errorf("invalid timeout_ms %q: %w", args[2], err)
				}
				timeoutMs = v
			}
		}
		if timeoutMs <= 0 {
			return fmt.Errorf("timeout_ms must be > 0, got %d", timeoutMs)
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		if client != nil {
			decision, err := client.ReconcileCanary(context.Background(), cfg.App.OrgID, cfg.App.Name, cfg.App.Healthcheck, timeoutMs)
			if err != nil {
				return err
			}
			return writeJSON(stdout, decision)
		}
		timeout := time.Duration(timeoutMs) * time.Millisecond
		interval := 50 * time.Millisecond
		if timeout < interval {
			interval = timeout
		}
		decision, err := daemon.EvaluateAndReconcileCanary(context.Background(), d, cfg.App.OrgID, cfg.App.Name, cfg.App.Healthcheck, interval, timeout)
		if err != nil {
			return err
		}
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		return writeJSON(stdout, decision)

	case "prune":
		dir := "."
		keepLast := 5
		switch len(args) {
		case 2:
			if v, err := strconv.Atoi(args[1]); err == nil {
				keepLast = v
			} else {
				dir = args[1]
			}
		default:
			if len(args) >= 3 {
				dir = args[1]
				v, err := strconv.Atoi(args[2])
				if err != nil {
					return fmt.Errorf("invalid keep_last %q: %w", args[2], err)
				}
				keepLast = v
			}
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		var pruned int
		if client != nil {
			pruned, err = client.PruneSnapshots(context.Background(), cfg.App.OrgID, cfg.App.Name, keepLast)
			if err != nil {
				return err
			}
		} else {
			pruned, err = d.Storage().PruneSnapshots(cfg.App.OrgID, cfg.App.Name, keepLast)
			if err != nil {
				return err
			}
		}
		return writeJSON(stdout, map[string]any{
			"org_id":    cfg.App.OrgID,
			"app_name":  cfg.App.Name,
			"keep_last": keepLast,
			"pruned":    pruned,
		})

	case "verify-snapshot":
		dir := "."
		if len(args) > 1 {
			dir = args[1]
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		meta, err := d.Storage().VerifySnapshot(cfg.App.OrgID, cfg.App.Name)
		if err != nil {
			return err
		}
		return writeJSON(stdout, meta)

	case "backup":
		if len(args) < 2 {
			return errors.New("usage: smallcloud backup [dir] <dest.tar.gz>")
		}
		dir := "."
		destPath := args[1]
		if len(args) >= 3 {
			dir = args[1]
			destPath = args[2]
		}
		cfg, err := config.LoadFile(filepath.Join(dir, "smallcloud.toml"))
		if err != nil {
			return err
		}
		if client != nil {
			if err := client.DownloadBackup(context.Background(), cfg.App.OrgID, cfg.App.Name, destPath); err != nil {
				return err
			}
			manifest, err := daemon.VerifyBackupBundle(destPath)
			if err != nil {
				return err
			}
			return writeJSON(stdout, manifest)
		}
		manifest, err := daemon.ExportBackupBundle(d, cfg.App.OrgID, cfg.App.Name, destPath)
		if err != nil {
			return err
		}
		return writeJSON(stdout, manifest)

	case "export":
		// Org-level offboarding bundle (MOAT-SWITCH-03): audit history,
		// snapshot lineage, app configs, bindings — one tar.gz.
		if len(args) < 2 {
			return errors.New("usage: smallcloud export <org_id> [dest.tar.gz]")
		}
		orgID := args[1]
		destPath := orgID + "-export.tar.gz"
		if len(args) >= 3 {
			destPath = args[2]
		}
		if client != nil {
			if err := client.DownloadExport(context.Background(), orgID, destPath); err != nil {
				return err
			}
			manifest, err := daemon.VerifyExportBundle(destPath)
			if err != nil {
				return err
			}
			return writeJSON(stdout, manifest)
		}
		// Hosted path (ADR-015): CP relays to the org's daemon and the
		// daemon push-uploads the bundle — bundles can exceed the tunnel
		// cap, so this streams the CP response straight to disk.
		if strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_URL")) != "" &&
			strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_TOKEN")) != "" {
			if err := cloudExportBundle(context.Background(), orgID, destPath); err != nil {
				return err
			}
			manifest, err := daemon.VerifyExportBundle(destPath)
			if err != nil {
				return err
			}
			return writeJSON(stdout, manifest)
		}
		manifest, err := daemon.ExportOrgBundle(d, orgID, destPath)
		if err != nil {
			return err
		}
		return writeJSON(stdout, manifest)

	case "restore-bundle":
		if len(args) < 2 {
			return errors.New("usage: smallcloud restore-bundle <bundle.tar.gz>")
		}
		if client != nil {
			manifest, err := client.RestoreBackup(context.Background(), args[1])
			if err != nil {
				return err
			}
			return writeJSON(stdout, manifest)
		}
		manifest, err := daemon.RestoreBackupBundle(d, args[1])
		if err != nil {
			return err
		}
		if err := d.SaveState(statePath); err != nil {
			return err
		}
		return writeJSON(stdout, manifest)

	case "nodes":
		if client == nil {
			return errors.New("nodes requires SMALLCLOUD_DAEMON_URL to be set")
		}
		nodes, err := client.ListNodes(context.Background())
		if err != nil {
			return err
		}
		return writeJSON(stdout, map[string]any{"nodes": nodes})

	case "eval":
		report, err := RunEvalSuite(stateDir)
		if err != nil {
			return err
		}
		if err := writeJSON(stdout, report); err != nil {
			return err
		}
		if !report.Passed {
			return errors.New("evaluation failed to meet acceptance thresholds")
		}
		return nil

	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// cloudDeploy routes a deploy through the control plane: uploads the
// source tar to CP (relayed to the org's linked daemon) then POSTs the
// deploy body to /v1/deploy. CP auth: SMALLCLOUD_CP_URL + SMALLCLOUD_CP_TOKEN.
// cloudDo builds an account-authed request executor against the CP.
func cloudDo(ctx context.Context) (func(method, path, contentType string, body []byte) ([]byte, int, error), error) {
	cpURL := strings.TrimRight(strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_URL")), "/")
	cpToken := strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_TOKEN"))
	if cpURL == "" || cpToken == "" {
		return nil, errors.New("deploy --cloud requires SMALLCLOUD_CP_URL and SMALLCLOUD_CP_TOKEN")
	}
	return func(method, path, contentType string, body []byte) ([]byte, int, error) {
		req, err := http.NewRequestWithContext(ctx, method, cpURL+path, bytes.NewReader(body))
		if err != nil {
			return nil, 0, err
		}
		req.Header.Set("Authorization", "Bearer "+cpToken)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		return b, resp.StatusCode, nil
	}, nil
}

// cloudExportBundle downloads an org export through the control plane
// (ADR-015). The CP streams the daemon-pushed bundle back verbatim —
// written via temp+rename so a failed download never leaves a
// half-written archive at destPath.
func cloudExportBundle(ctx context.Context, orgID, destPath string) error {
	cpURL := strings.TrimRight(strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_URL")), "/")
	cpToken := strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_TOKEN"))
	if cpURL == "" || cpToken == "" {
		return errors.New("cloud export requires SMALLCLOUD_CP_URL and SMALLCLOUD_CP_TOKEN")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		cpURL+"/v1/export?org_id="+url.QueryEscape(orgID), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cpToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("control plane export: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("control plane export failed (%d): %s",
			resp.StatusCode, strings.TrimSpace(string(b)))
	}
	tmp, err := os.CreateTemp(filepath.Dir(destPath), ".export-*.tar.gz")
	if err != nil {
		return fmt.Errorf("create export temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write export bundle: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close export bundle: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("rename export bundle %q: %w", destPath, err)
	}
	return nil
}

// cloudUploadSource pushes the tar through CP relay and returns the
// staged source_ref on the org's daemon. Bundles over the ~1MiB relay
// task bound go through the daemon's chunked-upload endpoints instead.
func cloudUploadSource(ctx context.Context, do func(string, string, string, []byte) ([]byte, int, error), cfg *config.Config, srcTar io.Reader) (string, error) {
	tar, err := io.ReadAll(io.LimitReader(srcTar, 1<<20+1))
	if err != nil {
		return "", fmt.Errorf("cloud upload read: %w", err)
	}
	if len(tar) > 1<<20 {
		return cloudUploadSourceChunked(ctx, do, cfg, io.MultiReader(bytes.NewReader(tar), srcTar))
	}
	upBody, code, err := do(http.MethodPut,
		fmt.Sprintf("/v1/apps/%s/%s/source", cfg.App.OrgID, cfg.App.Name),
		"application/x-tar", tar)
	if err != nil {
		return "", fmt.Errorf("cloud upload: %w", err)
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("cloud upload (%d): %s", code, strings.TrimSpace(string(upBody)))
	}
	var up struct {
		SourceRef string `json:"source_ref"`
	}
	if err := json.Unmarshal(upBody, &up); err != nil {
		return "", fmt.Errorf("cloud upload response: %w", err)
	}
	return up.SourceRef, nil
}

// cloudUploadSourceChunked streams the bundle as <=512KiB relay tasks and
// promotes it via the daemon's chunked source endpoints.
func cloudUploadSourceChunked(ctx context.Context, do func(string, string, string, []byte) ([]byte, int, error), cfg *config.Config, src io.Reader) (string, error) {
	var idb [16]byte
	if _, err := rand.Read(idb[:]); err != nil {
		return "", fmt.Errorf("cloud upload id: %w", err)
	}
	uploadID := hex.EncodeToString(idb[:])
	base := fmt.Sprintf("/v1/apps/%s/%s/source/chunks/%s", cfg.App.OrgID, cfg.App.Name, uploadID)

	h := sha256.New()
	stream := io.TeeReader(src, h)
	buf := make([]byte, 512<<10)
	index := 0
	fail := func(err error) (string, error) {
		_, _, _ = do(http.MethodDelete, base, "", nil)
		return "", err
	}
	for {
		n, rerr := io.ReadFull(stream, buf)
		if n > 0 {
			body, code, err := do(http.MethodPut,
				fmt.Sprintf("%s?index=%d", base, index), "application/octet-stream", buf[:n])
			if err != nil {
				return fail(fmt.Errorf("cloud upload chunk %d: %w", index, err))
			}
			if code != http.StatusNoContent {
				return fail(fmt.Errorf("cloud upload chunk %d (%d): %s", index, code, strings.TrimSpace(string(body))))
			}
			index++
		}
		if rerr != nil {
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				break
			}
			return fail(fmt.Errorf("cloud upload read: %w", rerr))
		}
	}
	if index == 0 {
		return fail(errors.New("cloud upload: empty source bundle"))
	}
	sha := hex.EncodeToString(h.Sum(nil))
	upBody, code, err := do(http.MethodPost, base+"/complete?sha256="+sha, "application/json", []byte("{}"))
	if err != nil {
		return "", fmt.Errorf("cloud upload complete: %w", err)
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("cloud upload complete (%d): %s", code, strings.TrimSpace(string(upBody)))
	}
	var up struct {
		SourceRef string `json:"source_ref"`
	}
	if err := json.Unmarshal(upBody, &up); err != nil {
		return "", fmt.Errorf("cloud upload response: %w", err)
	}
	return up.SourceRef, nil
}

func cloudDeploy(ctx context.Context, cfg *config.Config, releaseID string, srcTar io.Reader) (*daemon.DeploymentResult, error) {
	do, err := cloudDo(ctx)
	if err != nil {
		return nil, err
	}
	ref, err := cloudUploadSource(ctx, do, cfg, srcTar)
	if err != nil {
		return nil, err
	}
	deployBody, _ := json.Marshal(map[string]any{
		"config": cfg, "release_id": releaseID, "source_ref": ref,
	})
	resBody, code, err := do(http.MethodPost, "/v1/deploy", "application/json", deployBody)
	if err != nil {
		return nil, fmt.Errorf("cloud deploy: %w", err)
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("cloud deploy (%d): %s", code, strings.TrimSpace(string(resBody)))
	}
	var out daemon.DeploymentResult
	if err := json.Unmarshal(resBody, &out); err != nil {
		return nil, fmt.Errorf("cloud deploy response: %w", err)
	}
	return &out, nil
}

// cloudPreview deploys a preview through the same CP relay — upload tar
// then POST /v1/preview.
func cloudPreview(ctx context.Context, cfg *config.Config, preq daemon.PreviewRequest, srcTar io.Reader) (*daemon.PreviewResult, error) {
	do, err := cloudDo(ctx)
	if err != nil {
		return nil, err
	}
	ref, err := cloudUploadSource(ctx, do, cfg, srcTar)
	if err != nil {
		return nil, err
	}
	preq.SourceRef = ref
	body, _ := json.Marshal(preq)
	resBody, code, err := do(http.MethodPost, "/v1/preview", "application/json", body)
	if err != nil {
		return nil, fmt.Errorf("cloud preview: %w", err)
	}
	if code != http.StatusOK && code != http.StatusCreated {
		return nil, fmt.Errorf("cloud preview (%d): %s", code, strings.TrimSpace(string(resBody)))
	}
	var out daemon.PreviewResult
	if err := json.Unmarshal(resBody, &out); err != nil {
		return nil, fmt.Errorf("cloud preview response: %w", err)
	}
	return &out, nil
}
