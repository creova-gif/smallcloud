package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creova-gif/smallcloud/daemon"
	"github.com/creova-gif/smallcloud/pkg/config"
)

func testClientConfig() *config.Config {
	return &config.Config{
		App: config.AppConfig{
			Name:        "micro-crm",
			OrgID:       "org-alpha",
			Domain:      "crm.example.com",
			Port:        8000,
			Healthcheck: "/healthz",
			Runtime:     "dockerfile",
		},
		Resources: config.ResourcesConfig{
			CPUMillicores: 250,
			MemoryMB:      256,
		},
		Budget: config.BudgetConfig{
			MaxMonthlyUSD: 5.0,
			AlertAtPct:    80,
			HardStop:      true,
		},
		Storage: config.StorageConfig{
			SQLitePath: "/data/app.db",
			ReplicaURL: "gs://smallcloud-replicas/org-alpha/micro-crm",
			SyncMs:     1000,
		},
	}
}

func TestDaemonClientLifecycleAndAuth(t *testing.T) {
	tmp := t.TempDir()
	d := daemon.NewDaemon(filepath.Join(tmp, "cgroups"), filepath.Join(tmp, "replicas"))
	srv := httptest.NewServer(d.HandlerWithAuth("secret-tok"))
	defer srv.Close()

	client := NewDaemonClient(srv.URL, "secret-tok")
	ctx := context.Background()
	cfg := testClientConfig()

	res1, err := client.Deploy(ctx, cfg, "v1.0.0")
	if err != nil {
		t.Fatalf("deploy v1.0.0 failed: %v", err)
	}
	if res1.ReleaseID != "v1.0.0" || res1.ActiveColor != daemon.ColorBlue {
		t.Fatalf("unexpected first deploy result: %+v", res1)
	}

	res2, err := client.Deploy(ctx, cfg, "v1.1.0")
	if err != nil {
		t.Fatalf("deploy v1.1.0 failed: %v", err)
	}
	if res2.ReleaseID != "v1.1.0" || res2.ActiveColor != daemon.ColorGreen {
		t.Fatalf("unexpected second deploy result: %+v", res2)
	}

	rolledBack, err := client.Rollback(ctx, cfg.App.OrgID, cfg.App.Name)
	if err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	if rolledBack.ActiveReleaseID != "v1.0.0" || rolledBack.ActiveColor != daemon.ColorBlue {
		t.Fatalf("unexpected rollback route: %+v", rolledBack)
	}

	st, err := client.Status(ctx, cfg.App.OrgID, cfg.App.Name)
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if st.Route.ActiveReleaseID != "v1.0.0" || st.Budget.MaxMonthlyUSD != 5.0 {
		t.Fatalf("unexpected status: %+v", st)
	}

	if _, err := d.RecordSpend(cfg.App.OrgID, cfg.App.Name, 5.0); !errors.Is(err, daemon.ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded from RecordSpend, got %v", err)
	}

	if _, err := client.Deploy(ctx, cfg, "v1.2.0"); !errors.Is(err, daemon.ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded on 402 deploy, got %v", err)
	}

	budgetState, err := client.SetMaxBudget(ctx, cfg.App.OrgID, cfg.App.Name, 25.0)
	if err != nil {
		t.Fatalf("set max budget failed: %v", err)
	}
	if budgetState.MaxMonthlyUSD != 25.0 || budgetState.Halted {
		t.Fatalf("expected unhalted budget with max 25.0, got %+v", budgetState)
	}

	rolled, err := client.Rollover(ctx, time.Date(2099, 2, 1, 0, 0, 0, 0, time.UTC), true)
	if err != nil {
		t.Fatalf("rollover failed: %v", err)
	}
	if rolled != 1 {
		t.Fatalf("expected 1 rolled over app, got %d", rolled)
	}

	metered, err := client.Meter(ctx, cfg.App.OrgID, cfg.App.Name, 10.0)
	if err != nil {
		t.Fatalf("meter failed: %v", err)
	}
	if metered.CurrentUSD != 10.0 || metered.Halted {
		t.Fatalf("unexpected metered state: %+v", metered)
	}

	if _, err := client.Meter(ctx, cfg.App.OrgID, cfg.App.Name, 15.0); !errors.Is(err, daemon.ErrBudgetExceeded) {
		t.Fatalf("expected ErrBudgetExceeded on 402 meter, got %v", err)
	}

	apps, err := client.ListApps(ctx)
	if err != nil {
		t.Fatalf("list apps failed: %v", err)
	}
	if len(apps) != 1 || apps[0].OrgID != cfg.App.OrgID || apps[0].AppName != cfg.App.Name {
		t.Fatalf("unexpected listed apps: %+v", apps)
	}

	unauthClient := NewDaemonClient(srv.URL, "wrong-tok")
	_, err = unauthClient.Status(ctx, cfg.App.OrgID, cfg.App.Name)
	if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("expected 401 unauthorized error, got %v", err)
	}

	noTokenClient := NewDaemonClient(srv.URL, "")
	_, err = noTokenClient.Deploy(ctx, cfg, "v1.3.0")
	if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("expected 401 unauthorized error without token, got %v", err)
	}
}

func TestDaemonClientEventsAndDeleteApp(t *testing.T) {
	tmp := t.TempDir()
	d := daemon.NewDaemon(filepath.Join(tmp, "cgroups"), filepath.Join(tmp, "replicas"))
	srv := httptest.NewServer(d.HandlerWithAuth("secret-tok"))
	defer srv.Close()

	client := NewDaemonClient(srv.URL, "secret-tok")
	ctx := context.Background()
	cfg := testClientConfig()

	if _, err := client.Deploy(ctx, cfg, "v1.0.0"); err != nil {
		t.Fatalf("deploy failed: %v", err)
	}

	scopedEvents, err := client.Events(ctx, cfg.App.OrgID, cfg.App.Name, 10)
	if err != nil {
		t.Fatalf("scoped events failed: %v", err)
	}
	if len(scopedEvents) == 0 {
		t.Fatal("expected non-empty scoped events after deploy")
	}

	allEvents, err := client.Events(ctx, "", "", 0)
	if err != nil {
		t.Fatalf("all events failed: %v", err)
	}
	if len(allEvents) == 0 {
		t.Fatal("expected non-empty all events after deploy")
	}

	if err := client.DeleteApp(ctx, cfg.App.OrgID, cfg.App.Name); err != nil {
		t.Fatalf("delete app failed: %v", err)
	}

	apps, err := client.ListApps(ctx)
	if err != nil {
		t.Fatalf("list apps after delete failed: %v", err)
	}
	if len(apps) != 0 {
		t.Fatalf("expected 0 apps after delete, got %+v", apps)
	}

	if _, err := client.Status(ctx, cfg.App.OrgID, cfg.App.Name); err == nil {
		t.Fatal("expected status after delete to fail")
	}
}

func TestDaemonClientCanaryLogsOrgQuotaAndPrune(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/canary":
			var req struct {
				OrgID        string `json:"org_id"`
				AppName      string `json:"app_name"`
				CanaryWeight int    `json:"canary_weight"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode canary request: %v", err)
			}
			if req.OrgID != "org-alpha" || req.AppName != "micro-crm" || req.CanaryWeight != 25 {
				t.Fatalf("unexpected canary request: %+v", req)
			}
			_ = json.NewEncoder(w).Encode(daemon.RouteEntry{
				OrgID:            req.OrgID,
				AppName:          req.AppName,
				ActiveColor:      daemon.ColorBlue,
				ActiveReleaseID:  "v1.1.0",
				StandbyReleaseID: "v1.0.0",
				CanaryWeight:     req.CanaryWeight,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/logs":
			q := r.URL.Query()
			if q.Get("org_id") != "org-alpha" || q.Get("app_name") != "micro-crm" || q.Get("release_id") != "v1.0.0" || q.Get("tail") != "50" {
				t.Fatalf("unexpected logs query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"logs": "line1\nline2"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/org-quota":
			var req struct {
				OrgID         string  `json:"org_id"`
				MaxMonthlyUSD float64 `json:"max_monthly_usd"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode org-quota request: %v", err)
			}
			if req.OrgID != "org-alpha" || req.MaxMonthlyUSD != 25.5 {
				t.Fatalf("unexpected org-quota request: %+v", req)
			}
			_ = json.NewEncoder(w).Encode(daemon.OrgSpendSummary{
				OrgID:         req.OrgID,
				MaxMonthlyUSD: req.MaxMonthlyUSD,
				TotalSpendUSD: 3.25,
				AppCount:      2,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/org-quota":
			if r.URL.Query().Get("org_id") != "org-alpha" {
				t.Fatalf("unexpected org-quota query: %s", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(daemon.OrgSpendSummary{
				OrgID:         "org-alpha",
				MaxMonthlyUSD: 25.5,
				TotalSpendUSD: 3.25,
				AppCount:      2,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/prune":
			var req struct {
				OrgID    string `json:"org_id"`
				AppName  string `json:"app_name"`
				KeepLast int    `json:"keep_last"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode prune request: %v", err)
			}
			if req.OrgID != "org-alpha" || req.AppName != "micro-crm" || req.KeepLast != 3 {
				t.Fatalf("unexpected prune request: %+v", req)
			}
			_ = json.NewEncoder(w).Encode(map[string]int{"pruned": 2})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewDaemonClient(srv.URL, "secret-tok")
	ctx := context.Background()

	route, err := client.SetCanaryWeight(ctx, "org-alpha", "micro-crm", 25)
	if err != nil {
		t.Fatalf("SetCanaryWeight failed: %v", err)
	}
	if route.CanaryWeight != 25 || route.ActiveReleaseID != "v1.1.0" {
		t.Fatalf("unexpected canary route: %+v", route)
	}

	logs, err := client.Logs(ctx, "org-alpha", "micro-crm", "v1.0.0", 50)
	if err != nil {
		t.Fatalf("Logs failed: %v", err)
	}
	if logs != "line1\nline2" {
		t.Fatalf("unexpected logs: %q", logs)
	}

	setSummary, err := client.SetOrgQuota(ctx, "org-alpha", 25.5)
	if err != nil {
		t.Fatalf("SetOrgQuota failed: %v", err)
	}
	if setSummary.MaxMonthlyUSD != 25.5 || setSummary.AppCount != 2 {
		t.Fatalf("unexpected SetOrgQuota summary: %+v", setSummary)
	}

	gotSummary, err := client.OrgSummary(ctx, "org-alpha")
	if err != nil {
		t.Fatalf("OrgSummary failed: %v", err)
	}
	if gotSummary.MaxMonthlyUSD != 25.5 || gotSummary.TotalSpendUSD != 3.25 {
		t.Fatalf("unexpected OrgSummary: %+v", gotSummary)
	}

	pruned, err := client.PruneSnapshots(ctx, "org-alpha", "micro-crm", 3)
	if err != nil {
		t.Fatalf("PruneSnapshots failed: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("expected 2 pruned snapshots, got %d", pruned)
	}
}

func TestDaemonClientNodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/nodes/register":
			var req daemon.WorkerNode
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode register node request: %v", err)
			}
			_ = json.NewEncoder(w).Encode(req)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/nodes":
			_ = json.NewEncoder(w).Encode(map[string][]daemon.WorkerNode{
				"nodes": {{}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewDaemonClient(srv.URL, "secret-tok")
	ctx := context.Background()

	if _, err := client.RegisterNode(ctx, daemon.WorkerNode{}); err != nil {
		t.Fatalf("RegisterNode failed: %v", err)
	}

	nodes, err := client.ListNodes(ctx)
	if err != nil {
		t.Fatalf("ListNodes failed: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("expected 1 node, got %d", len(nodes))
	}
}

func TestDaemonClientDownloadBackup(t *testing.T) {
	payload := []byte("fake-gzip-backup-archive-bytes")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/v1/backup" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		q := r.URL.Query()
		if q.Get("org_id") != "org-alpha" || q.Get("app") != "micro-crm" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid query"}`))
			return
		}
		w.Header().Set("Content-Type", "application/gzip")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	ctx := context.Background()
	destDir := t.TempDir()
	destPath := filepath.Join(destDir, "nested", "backup.tar.gz")

	client := NewDaemonClient(srv.URL, "secret-tok")
	if err := client.DownloadBackup(ctx, "org-alpha", "micro-crm", destPath); err != nil {
		t.Fatalf("DownloadBackup failed: %v", err)
	}
	got, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("read downloaded backup: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("downloaded backup mismatch: got %q, want %q", got, payload)
	}

	entries, err := os.ReadDir(filepath.Dir(destPath))
	if err != nil {
		t.Fatalf("readdir dest: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "backup.tar.gz" {
		t.Fatalf("expected only backup.tar.gz in dest dir, got %+v", entries)
	}

	unauthPath := filepath.Join(destDir, "unauth.tar.gz")
	unauthClient := NewDaemonClient(srv.URL, "wrong-tok")
	err = unauthClient.DownloadBackup(ctx, "org-alpha", "micro-crm", unauthPath)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error, got %v", err)
	}
	if _, statErr := os.Stat(unauthPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected no file written on error, got %v", statErr)
	}
}

func TestDaemonClientRestoreBackup(t *testing.T) {
	payload := []byte("fake-gzip-restore-archive-bytes")
	bundlePath := filepath.Join(t.TempDir(), "restore.tar.gz")
	if err := os.WriteFile(bundlePath, payload, 0o600); err != nil {
		t.Fatalf("write bundle file: %v", err)
	}

	wantManifest := daemon.BackupManifest{
		Version:   "1",
		CreatedAt: time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC),
		OrgID:     "org-alpha",
		AppName:   "micro-crm",
		Snapshot: &daemon.SnapshotMetadata{
			OrgID:      "org-alpha",
			AppName:    "micro-crm",
			Generation: 2,
			SizeBytes:  128,
			SHA256:     "abc123",
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/restore" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Content-Type") != "application/gzip" {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			_, _ = w.Write([]byte(`{"error":"expected application/gzip"}`))
			return
		}
		gotBody, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read request body: %v", err)
		}
		if string(gotBody) != string(payload) {
			t.Fatalf("uploaded bundle mismatch: got %q, want %q", gotBody, payload)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(wantManifest)
	}))
	defer srv.Close()

	ctx := context.Background()
	client := NewDaemonClient(srv.URL, "secret-tok")
	gotManifest, err := client.RestoreBackup(ctx, bundlePath)
	if err != nil {
		t.Fatalf("RestoreBackup failed: %v", err)
	}
	if gotManifest.OrgID != wantManifest.OrgID || gotManifest.AppName != wantManifest.AppName {
		t.Fatalf("unexpected manifest tenant: %+v", gotManifest)
	}
	if gotManifest.Snapshot == nil || gotManifest.Snapshot.SHA256 != wantManifest.Snapshot.SHA256 {
		t.Fatalf("unexpected manifest snapshot: %+v", gotManifest.Snapshot)
	}

	unauthClient := NewDaemonClient(srv.URL, "wrong-tok")
	if _, err := unauthClient.RestoreBackup(ctx, bundlePath); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error, got %v", err)
	}

	if _, err := client.RestoreBackup(ctx, filepath.Join(t.TempDir(), "missing.tar.gz")); err == nil {
		t.Fatal("expected error for missing bundle file")
	}
}

func TestDaemonClientReconcileCanary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/canary/reconcile" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req struct {
			OrgID      string `json:"org_id"`
			AppName    string `json:"app_name"`
			HealthPath string `json:"health_path"`
			TimeoutMs  int    `json:"timeout_ms"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode reconcile request: %v", err)
		}
		if req.OrgID != "org-alpha" || req.AppName != "micro-crm" || req.HealthPath != "/healthz" || req.TimeoutMs != 1500 {
			t.Fatalf("unexpected reconcile request: %+v", req)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(daemon.CanaryDecision{
			OrgID:           req.OrgID,
			AppName:         req.AppName,
			StandbyUpstream: "127.0.0.1:9001",
			Healthy:         true,
			Action:          "promoted",
		})
	}))
	defer srv.Close()

	client := NewDaemonClient(srv.URL, "secret-tok")
	ctx := context.Background()

	dec, err := client.ReconcileCanary(ctx, "org-alpha", "micro-crm", "/healthz", 1500)
	if err != nil {
		t.Fatalf("ReconcileCanary failed: %v", err)
	}
	if dec.OrgID != "org-alpha" || dec.AppName != "micro-crm" || !dec.Healthy || dec.Action != "promoted" || dec.StandbyUpstream != "127.0.0.1:9001" {
		t.Fatalf("unexpected CanaryDecision: %+v", dec)
	}

	unauthClient := NewDaemonClient(srv.URL, "wrong-tok")
	if _, err := unauthClient.ReconcileCanary(ctx, "org-alpha", "micro-crm", "/healthz", 1500); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error, got %v", err)
	}
}

func TestDaemonClientHeartbeatAndRemoveNode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/nodes/heartbeat":
			var req struct {
				ID         string `json:"id"`
				ActiveApps int    `json:"active_apps"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode heartbeat request: %v", err)
			}
			if req.ID == "missing" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"worker node not found"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(daemon.WorkerNode{
				ID:         req.ID,
				Address:    "10.0.0.1:8080",
				ActiveApps: req.ActiveApps,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/nodes":
			id := r.URL.Query().Get("id")
			if id == "missing" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"worker node not found"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"deleted": true,
				"id":      id,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewDaemonClient(srv.URL, "secret-tok")
	unauthClient := NewDaemonClient(srv.URL, "wrong-tok")
	ctx := context.Background()

	node, err := client.HeartbeatNode(ctx, "worker-1", 4)
	if err != nil {
		t.Fatalf("HeartbeatNode failed: %v", err)
	}
	if node.ID != "worker-1" || node.ActiveApps != 4 {
		t.Fatalf("unexpected heartbeat node: %+v", node)
	}

	if _, err := client.HeartbeatNode(ctx, "missing", 1); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("expected 404 error from HeartbeatNode, got %v", err)
	}

	if _, err := unauthClient.HeartbeatNode(ctx, "worker-1", 1); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error from HeartbeatNode, got %v", err)
	}

	if err := client.RemoveNode(ctx, "worker-1"); err != nil {
		t.Fatalf("RemoveNode failed: %v", err)
	}

	if err := client.RemoveNode(ctx, "missing"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("expected 404 error from RemoveNode, got %v", err)
	}

	if err := unauthClient.RemoveNode(ctx, "worker-1"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error from RemoveNode, got %v", err)
	}
}

func TestDaemonClientSelectNode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/v1/nodes/select" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		region := r.URL.Query().Get("region")
		switch region {
		case "us-east":
			_ = json.NewEncoder(w).Encode(daemon.WorkerNode{
				ID:         "worker-east-1",
				Address:    "10.0.1.10:8080",
				Region:     "us-east",
				Healthy:    true,
				MaxApps:    20,
				ActiveApps: 2,
			})
		case "":
			_ = json.NewEncoder(w).Encode(daemon.WorkerNode{
				ID:         "worker-any-1",
				Address:    "10.0.0.10:8080",
				Region:     "eu-west",
				Healthy:    true,
				MaxApps:    20,
				ActiveApps: 1,
			})
		case "ap-south":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"no healthy worker node available"}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"unexpected region"}`))
		}
	}))
	defer srv.Close()

	client := NewDaemonClient(srv.URL, "secret-tok")
	unauthClient := NewDaemonClient(srv.URL, "wrong-tok")
	ctx := context.Background()

	node, err := client.SelectNode(ctx, "us-east")
	if err != nil {
		t.Fatalf("SelectNode us-east failed: %v", err)
	}
	if node.ID != "worker-east-1" || node.Region != "us-east" || node.Address != "10.0.1.10:8080" {
		t.Fatalf("unexpected selected node: %+v", node)
	}

	anyNode, err := client.SelectNode(ctx, "")
	if err != nil {
		t.Fatalf("SelectNode empty region failed: %v", err)
	}
	if anyNode.ID != "worker-any-1" || anyNode.Region != "eu-west" {
		t.Fatalf("unexpected any-region node: %+v", anyNode)
	}

	if _, err := client.SelectNode(ctx, "ap-south"); err == nil || !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), "no healthy worker node available") {
		t.Fatalf("expected 503 error from SelectNode, got %v", err)
	}

	if _, err := unauthClient.SelectNode(ctx, "us-east"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error from SelectNode, got %v", err)
	}
}

// Value: protects=the EXP-A/B DaemonClient wrappers (tokens, bindings,
// alerts, alert channels, previews, env reveal, cloud link, drill/restore);
// fails_when=a client method hits the wrong route/method or mis-decodes the
// response — the daemon tests can't see client-side path typos;
// why_new=client_test.go covered only the pre-EXP lifecycle methods;
// seam=none; no_claim=TLS/streaming edge cases and CP-side handlers.
func TestDaemonClientExpSurface(t *testing.T) {
	tmp := t.TempDir()
	d := daemon.NewDaemon(filepath.Join(tmp, "cgroups"), filepath.Join(tmp, "replicas"))
	srv := httptest.NewServer(d.HandlerWithAuth("secret-tok"))
	defer srv.Close()

	client := NewDaemonClient(srv.URL, "secret-tok")
	ctx := context.Background()

	// Scoped tokens: mint → list → revoke.
	secret, rec, err := client.MintToken(ctx, "ci", "acme", "")
	if err != nil {
		t.Fatalf("MintToken failed: %v", err)
	}
	if !strings.HasPrefix(secret, "sc_") || rec.ID == "" || rec.SecretSHA256 == "" {
		t.Fatalf("unexpected mint result: %+v", rec)
	}
	if rec.OrgScope != "acme" {
		t.Fatalf("expected org_scope acme, got %q", rec.OrgScope)
	}
	tokens, err := client.ListTokens(ctx)
	if err != nil {
		t.Fatalf("ListTokens failed: %v", err)
	}
	found := false
	for _, tok := range tokens {
		if tok.ID == rec.ID {
			found = true
			if tok.SecretSHA256 == "" {
				t.Fatal("listed token missing secret hash")
			}
		}
	}
	if !found {
		t.Fatalf("minted token %s not listed: %+v", rec.ID, tokens)
	}
	if err := client.RevokeToken(ctx, rec.ID); err != nil {
		t.Fatalf("RevokeToken failed: %v", err)
	}
	tokens, _ = client.ListTokens(ctx)
	for _, tok := range tokens {
		if tok.ID == rec.ID && !tok.Revoked {
			t.Fatal("token not marked revoked after RevokeToken")
		}
	}
	if err := client.RevokeToken(ctx, "tok_missing"); err == nil {
		t.Fatal("expected revoking an unknown token to fail")
	}
	// App scope requires a concrete org.
	if _, _, err := client.MintToken(ctx, "bad", "", "api"); err == nil {
		t.Fatal("expected app_scope with wildcard org to fail")
	}

	// Repo bindings CRUD.
	bound, err := client.PutBinding(ctx, daemon.RepoBinding{
		Repo: "Octo/Widgets", OrgID: "acme", AppName: "api", Branch: "main",
	})
	if err != nil {
		t.Fatalf("PutBinding failed: %v", err)
	}
	if bound.Repo != "octo/widgets" {
		t.Fatalf("expected normalized repo, got %q", bound.Repo)
	}
	bindings, err := client.ListBindings(ctx)
	if err != nil || len(bindings) != 1 {
		t.Fatalf("ListBindings: %v %+v", err, bindings)
	}
	if err := client.DeleteBinding(ctx, "octo/widgets", "acme"); err != nil {
		t.Fatalf("DeleteBinding failed: %v", err)
	}
	bindings, _ = client.ListBindings(ctx)
	if len(bindings) != 0 {
		t.Fatalf("binding still present: %+v", bindings)
	}
	if err := client.DeleteBinding(ctx, "octo/widgets", "acme"); err == nil {
		t.Fatal("expected deleting a missing binding to fail")
	}

	// Alert rules and the org webhook channel.
	rule, err := client.PutAlert(ctx, daemon.AlertRule{
		OrgID: "acme", AppName: "api", Metric: "budget_spend_pct",
		Op: "gte", Threshold: 80, Severity: "warning", Enabled: true,
	})
	if err != nil {
		t.Fatalf("PutAlert failed: %v", err)
	}
	if rule.ID == "" {
		t.Fatal("PutAlert returned no rule id")
	}
	statuses, err := client.ListAlerts(ctx, "acme")
	if err != nil {
		t.Fatalf("ListAlerts failed: %v", err)
	}
	found = false
	for _, st := range statuses {
		if st.ID == rule.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("alert rule %s not listed: %+v", rule.ID, statuses)
	}
	if err := client.DeleteAlert(ctx, "acme", rule.ID); err != nil {
		t.Fatalf("DeleteAlert failed: %v", err)
	}

	ch, err := client.PutAlertChannel(ctx, "acme", daemon.AlertChannel{
		Kind: "webhook", URL: "https://hooks.example.com/alerts", Secret: "whsec",
	})
	if err != nil {
		t.Fatalf("PutAlertChannel failed: %v", err)
	}
	if ch.URL != "https://hooks.example.com/alerts" || ch.Secret != "" {
		t.Fatalf("channel secret must be write-only: %+v", ch)
	}
	gotCh, err := client.GetAlertChannel(ctx, "acme")
	if err != nil || gotCh == nil || gotCh.URL != ch.URL || gotCh.Secret != "" {
		t.Fatalf("GetAlertChannel: %v %+v", err, gotCh)
	}
	if err := client.DeleteAlertChannel(ctx, "acme"); err != nil {
		t.Fatalf("DeleteAlertChannel failed: %v", err)
	}

	// Deploy a parent, then exercise previews + env reveal over HTTP.
	cfg := testClientConfig()
	if _, err := client.Deploy(ctx, cfg, "v1.0.0"); err != nil {
		t.Fatalf("deploy failed: %v", err)
	}
	pres, err := client.ListPreviews(ctx, cfg.App.OrgID, cfg.App.Name)
	if err != nil || len(pres) != 0 {
		t.Fatalf("ListPreviews on fresh app: %v %+v", err, pres)
	}
	prev, err := client.DeployPreview(ctx, daemon.PreviewRequest{
		OrgID: cfg.App.OrgID, AppName: cfg.App.Name, PreviewID: "t3st",
	})
	if err != nil {
		t.Fatalf("DeployPreview failed: %v", err)
	}
	if prev.Slug != cfg.App.Name+"-pt3st" {
		t.Fatalf("unexpected preview slug %q", prev.Slug)
	}
	pres, err = client.ListPreviews(ctx, cfg.App.OrgID, cfg.App.Name)
	if err != nil || len(pres) != 1 {
		t.Fatalf("ListPreviews after deploy: %v %+v", err, pres)
	}
	if err := client.DeletePreview(ctx, cfg.App.OrgID, cfg.App.Name, prev.PreviewID); err != nil {
		t.Fatalf("DeletePreview failed: %v", err)
	}
	pres, _ = client.ListPreviews(ctx, cfg.App.OrgID, cfg.App.Name)
	if len(pres) != 0 {
		t.Fatalf("preview still listed: %+v", pres)
	}

	keys, err := client.AppEnvKeys(ctx, cfg.App.OrgID, cfg.App.Name)
	if err != nil {
		t.Fatalf("AppEnvKeys failed: %v", err)
	}
	keys, err = client.UpdateAppEnv(ctx, cfg.App.OrgID, cfg.App.Name,
		map[string]string{"API_KEY": "s3cret"}, nil)
	if err != nil {
		t.Fatalf("UpdateAppEnv failed: %v", err)
	}
	found = false
	for _, k := range keys {
		if k == "API_KEY" {
			found = true
		}
	}
	if !found {
		t.Fatalf("API_KEY missing from env keys: %v", keys)
	}
	revealed, err := client.RevealAppEnv(ctx, cfg.App.OrgID, cfg.App.Name)
	if err != nil || revealed["API_KEY"] != "s3cret" {
		t.Fatalf("RevealAppEnv: %v %+v", err, revealed)
	}

	// Cloud link status/unlink with no CP configured.
	if _, err := client.CloudLinkStatus(ctx); err != nil {
		t.Fatalf("CloudLinkStatus failed: %v", err)
	}
	if err := client.CloudUnlink(ctx); err != nil {
		t.Fatalf("CloudUnlink failed: %v", err)
	}

	// Drill/restore on an unknown app surface the daemon's 404/400 as errors.
	if _, err := client.Drill(ctx, "org-alpha", "no-such-app"); err == nil {
		t.Fatal("expected Drill on missing app to fail")
	}
	if _, err := client.RestoreSnapshot(ctx, "org-alpha", "no-such-app"); err == nil {
		t.Fatal("expected RestoreSnapshot on missing app to fail")
	}
}
