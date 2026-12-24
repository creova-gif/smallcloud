package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeLitestream writes a shell script that sleeps forever — enough to prove
// spawn/restart/stop without a real litestream install.
func fakeLitestream(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "litestream-fake")
	script := "#!/bin/sh\nsleep 3600\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake litestream: %v", err)
	}
	return bin
}

// crashLitestream exits immediately — the supervisor should back off + restart.
func crashLitestream(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "litestream-crash")
	script := "#!/bin/sh\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write crash litestream: %v", err)
	}
	return bin
}

func waitState(s *LitestreamSupervisor, key, want string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if st := s.Status(key); st != nil && st.State == want {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func TestLitestreamStartStop(t *testing.T) {
	dir := t.TempDir()
	s := NewLitestreamSupervisor(dir, nil)
	s.SetBin(fakeLitestream(t, dir))

	st := s.Start("org-alpha/micro-crm", ReplicaSpec{
		DBPath: filepath.Join(dir, "app.db"), ReplicaURL: "s3://bucket/app", SyncMs: 1000,
	})
	if st.State != "running" {
		t.Fatalf("expected running, got %+v", st)
	}
	yml := filepath.Join(dir, "litestream", "org-alpha/micro-crm.yml")
	body, err := os.ReadFile(yml)
	if err != nil {
		t.Fatalf("yml not written: %v", err)
	}
	if got := string(body); !contains(got, "s3://bucket/app") || contains(got, "lease:") {
		t.Fatalf("s3 replica should emit url+creds and no lease stanza (unsupported by litestream config), got:\n%s", got)
	}

	s.Stop("org-alpha/micro-crm")
	if !waitState(s, "org-alpha/micro-crm", "stopped", 2*time.Second) {
		t.Fatalf("expected stopped, got %+v", s.Status("org-alpha/micro-crm"))
	}
}

func TestLitestreamNoLeaseForGCS(t *testing.T) {
	dir := t.TempDir()
	s := NewLitestreamSupervisor(dir, nil)
	s.SetBin(fakeLitestream(t, dir))
	s.Start("org-alpha/micro-crm", ReplicaSpec{
		DBPath: filepath.Join(dir, "app.db"), ReplicaURL: "gs://bucket/app", SyncMs: 1000,
	})
	body, err := os.ReadFile(filepath.Join(dir, "litestream", "org-alpha/micro-crm.yml"))
	if err != nil {
		t.Fatalf("yml: %v", err)
	}
	if contains(string(body), "lease:") {
		t.Fatal("GCS replica must not emit the S3 CAS lease stanza")
	}
	s.Shutdown()
}

func TestLitestreamCrashBackoff(t *testing.T) {
	dir := t.TempDir()
	s := NewLitestreamSupervisor(dir, nil)
	s.SetBin(crashLitestream(t, dir))
	s.Start("org-alpha/micro-crm", ReplicaSpec{
		DBPath: filepath.Join(dir, "app.db"), ReplicaURL: "s3://bucket/app", SyncMs: 1000,
	})
	if !waitState(s, "org-alpha/micro-crm", "backoff", 2*time.Second) {
		t.Fatalf("expected backoff, got %+v", s.Status("org-alpha/micro-crm"))
	}
	s.Shutdown()
}

func TestLitestreamMissingBinaryDeclared(t *testing.T) {
	dir := t.TempDir()
	s := NewLitestreamSupervisor(dir, nil)
	s.SetBin(filepath.Join(dir, "nonexistent"))
	st := s.Start("org-alpha/micro-crm", ReplicaSpec{
		DBPath: "x.db", ReplicaURL: "s3://bucket/app", SyncMs: 1000,
	})
	// A bogus-but-present path spawns and immediately exits → backoff; an
	// absent PATH lookup → missing_binary. Either is a declared non-crash.
	if st.State != "missing_binary" && st.State != "running" && st.State != "backoff" {
		t.Fatalf("unexpected state %+v", st)
	}
	s.Shutdown()
}

func TestLitestreamNoReplicaDeclared(t *testing.T) {
	s := NewLitestreamSupervisor(t.TempDir(), nil)
	st := s.Start("org-alpha/micro-crm", ReplicaSpec{DBPath: "x.db"})
	if st.State != "no_replica" {
		t.Fatalf("expected no_replica, got %+v", st)
	}
}

func contains(hay, needle string) bool {
	return len(hay) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(hay); i++ {
			if hay[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}

func TestDrillNoReplica(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	cfg := sampleConfig()
	cfg.Storage.ReplicaURL = ""
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	if _, err := d.Drill(context.Background(), "org-alpha", "micro-crm"); err == nil {
		t.Fatal("expected ErrNoReplica")
	}
}

func TestDrillEmitsReceipt(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	stateDir := t.TempDir()
	d.SetStateDir(stateDir, 1<<20)
	d.SetRuntime(&stubContainerRuntime{upstream: "127.0.0.1:18001"})
	cfg := sampleConfig()
	cfg.Storage.ReplicaURL = "s3://bucket/micro-crm"
	cfg.Storage.SQLitePath = filepath.Join(t.TempDir(), "app.db")
	if err := os.WriteFile(cfg.Storage.SQLitePath, []byte("sqlite-ish"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	// A snapshot gives the drill something to measure lag against.
	if _, err := d.storage.SyncWAL(cfg.App.OrgID, cfg.App.Name, cfg.Storage.SQLitePath); err != nil {
		t.Fatalf("sync wal: %v", err)
	}
	rec, err := d.Drill(context.Background(), cfg.App.OrgID, cfg.App.Name)
	if err != nil {
		t.Fatalf("drill: %v", err)
	}
	if !rec.RestoredRunning {
		t.Fatalf("drill must leave the app running: %+v", rec)
	}
	if rec.RPOBoundMs < 0 {
		t.Fatalf("expected measured rpo bound, got %+v", rec)
	}
	found := false
	for _, e := range d.audit.Snapshot() {
		if e.Type == "litestream_drill" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected litestream_drill audit")
	}

	// The receipt is queryable state, not just a log line: /v1/status
	// exposes it and it survives a state reload (MOAT-TRUST-04).
	st, err := d.Status(cfg.App.OrgID, cfg.App.Name)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.LastDrill == nil || st.LastDrill.RPOBoundMs != rec.RPOBoundMs ||
		st.LastDrill.DrillAt != rec.DrillAt || st.LastDrill.RestoredRunning != rec.RestoredRunning {
		t.Fatalf("status last_drill = %+v, want %+v", st.LastDrill, rec)
	}

	// Drill usage and the measured RPO bound are scrapeable counters/gauges.
	h := d.HandlerWithAuth("secret")
	mreq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mreq.Header.Set("Authorization", "Bearer secret")
	mrec := httptest.NewRecorder()
	h.ServeHTTP(mrec, mreq)
	if mrec.Code != http.StatusOK {
		t.Fatalf("metrics status: %d", mrec.Code)
	}
	body := mrec.Body.String()
	for _, want := range []string{
		"smallcloud_drills_total 1\n",
		`smallcloud_app_last_drill_rpo_bound_ms{org_id="org-alpha",app="micro-crm"}`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected %q in /metrics, got:\n%s", want, body)
		}
	}

	d2 := NewDaemon(t.TempDir(), t.TempDir())
	if err := d2.LoadState(filepath.Join(stateDir, "state.json")); err != nil {
		t.Fatalf("reload state: %v", err)
	}
	meta := d2.appMeta[tenantKey(cfg.App.OrgID, cfg.App.Name)]
	if meta.LastDrill == nil || meta.LastDrill.RPOBoundMs != rec.RPOBoundMs {
		t.Fatalf("persisted last_drill = %+v, want rpo_bound_ms=%d", meta.LastDrill, rec.RPOBoundMs)
	}
}

// A promoted edge node's live DB lives at PromotedDBPath (the edge
// replica subtree), not the hostdata backing path. syncWALIfPresent
// must prefer it — otherwise every scheduled drill on a promoted app
// reports rpo_bound_ms=-1 forever (found by the TRUST-04 staging
// drill enablement).
func TestDrillEmitsReceiptForPromotedApp(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	d.SetRuntime(&stubContainerRuntime{upstream: "127.0.0.1:18001"})
	cfg := sampleConfig()
	cfg.Storage.ReplicaURL = "s3://bucket/micro-crm"
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	// Promote: live DB moves to the edge-replica path; hostdata stays
	// absent, exactly like a real promotion on a former shadow node.
	key := tenantKey(cfg.App.OrgID, cfg.App.Name)
	dbDir := filepath.Join(d.storage.ReplicaDir(), "edge", cfg.App.OrgID, cfg.App.Name)
	if err := os.MkdirAll(dbDir, 0o750); err != nil {
		t.Fatal(err)
	}
	promotedPath := filepath.Join(dbDir, "app.db")
	if err := os.WriteFile(promotedPath, []byte("promoted-live-db"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.metaMu.Lock()
	m := d.appMeta[key]
	m.Promoted = true
	m.PromotedDBPath = promotedPath
	d.appMeta[key] = m
	d.metaMu.Unlock()

	if _, err := d.SyncAllWAL(); err != nil {
		t.Fatalf("sync wal: %v", err)
	}
	snaps, err := d.storage.ListSnapshots(cfg.App.OrgID, cfg.App.Name)
	if err != nil || len(snaps) == 0 {
		t.Fatalf("expected snapshot from promoted db path, snaps=%v err=%v", snaps, err)
	}

	rec, err := d.Drill(context.Background(), cfg.App.OrgID, cfg.App.Name)
	if err != nil {
		t.Fatalf("drill: %v", err)
	}
	if !rec.RestoredRunning {
		t.Fatalf("drill must leave the app running: %+v", rec)
	}
	if rec.RPOBoundMs < 0 {
		t.Fatalf("promoted app drill must measure rpo bound, got %+v", rec)
	}
}

func TestDeployStartsReplicaProcess(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(filepath.Join(dir, "state"), 1<<20)
	d.litestream.Load().SetBin(fakeLitestream(t, dir))
	d.SetRuntime(&stubContainerRuntime{upstream: "127.0.0.1:18001"})
	cfg := sampleConfig()
	cfg.Storage.ReplicaURL = "s3://bucket/micro-crm"
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	st := d.replicaStatus("org-alpha/micro-crm")
	if st == nil || st.State != "running" {
		t.Fatalf("expected replica running after deploy, got %+v", st)
	}
	if err := d.DeleteApp("org-alpha", "micro-crm"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if st := d.replicaStatus("org-alpha/micro-crm"); st != nil {
		t.Fatalf("delete should remove replica, got %+v", st)
	}
	d.ShutdownLitestream()
}

func TestReplicaStatusSurfacedOnStatus(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(filepath.Join(dir, "state"), 1<<20)
	d.litestream.Load().SetBin(fakeLitestream(t, dir))
	d.SetRuntime(&stubContainerRuntime{upstream: "127.0.0.1:18001"})
	cfg := sampleConfig()
	cfg.Storage.ReplicaURL = "s3://bucket/micro-crm"
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	status, err := d.Status("org-alpha", "micro-crm")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.Litestream == nil || status.Litestream.State != "running" {
		t.Fatalf("status.litestream missing: %+v", status.Litestream)
	}
	d.ShutdownLitestream()
}

func TestRenderYMLSyncDefault(t *testing.T) {
	yml := renderLitestreamYML(ReplicaSpec{DBPath: "/data/app.db", ReplicaURL: "s3://b/x"})
	if !contains(yml, "sync-interval: 1000ms") {
		t.Fatalf("zero sync should default 1000ms:\n%s", yml)
	}
}

func ExampleLitestreamSupervisor_Start() {
	dir, _ := os.MkdirTemp("", "ls-")
	s := NewLitestreamSupervisor(dir, nil)
	st := s.Start("org/app", ReplicaSpec{DBPath: "/data/app.db"})
	fmt.Println(st.State)
	// Output: no_replica
}

func TestRestoreSnapshotRollsBackDB(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	rt := &stubContainerRuntime{upstream: "10.0.0.9:18001"}
	d.SetRuntime(rt)
	cfg := sampleConfig()
	// sqlite_path is a container path; the host backing is confined to
	// the daemon storage root (hostdata/<org>/<app>/...).
	cfg.Storage.SQLitePath = "/data/app.db"
	dbPath := d.resolveHostSQLitePath(cfg.App.OrgID, cfg.App.Name, cfg.Storage.SQLitePath)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	// Replica captures v1; live file then diverges to v2 without a sync.
	if err := os.WriteFile(dbPath, []byte("v1-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.storage.SyncWAL(cfg.App.OrgID, cfg.App.Name, dbPath); err != nil {
		t.Fatalf("sync wal: %v", err)
	}
	if err := os.WriteFile(dbPath, []byte("v2-corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate the container dying on Stop so ensureReleaseRunning restarts.
	rt.dead = true
	snap, err := d.RestoreSnapshot(context.Background(), cfg.App.OrgID, cfg.App.Name)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	got, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v1-payload" {
		t.Fatalf("live db = %q, want replica payload", got)
	}
	if snap.SHA256 == "" {
		t.Fatal("expected snapshot metadata")
	}
	if len(rt.stopped) == 0 || len(rt.started) != 2 {
		t.Fatalf("expected stop+restart, stopped=%v started=%d", rt.stopped, len(rt.started))
	}
	found := false
	for _, e := range d.audit.Snapshot() {
		if e.Type == "snapshot_restored" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected snapshot_restored audit event")
	}
}

func TestRestoreSnapshotNoReplica(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetRuntime(&stubContainerRuntime{upstream: "10.0.0.9:18001"})
	cfg := sampleConfig()
	cfg.Storage.ReplicaURL = ""
	cfg.Storage.SQLitePath = filepath.Join(t.TempDir(), "app.db")
	if err := os.WriteFile(cfg.Storage.SQLitePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	// Deploy auto-syncs a replica — remove it to simulate none available.
	if err := os.RemoveAll(d.storage.ReplicaDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.RestoreSnapshot(context.Background(), cfg.App.OrgID, cfg.App.Name); err == nil {
		t.Fatal("expected error with no replica")
	}
}

func TestLitestreamRemoveDeletesConfig(t *testing.T) {
	dir := t.TempDir()
	s := NewLitestreamSupervisor(dir, nil)
	key := "org-alpha/micro-crm"
	yml := filepath.Join(dir, "litestream", key+".yml")
	if err := os.MkdirAll(filepath.Dir(yml), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(yml, []byte("dbs:\n  - path: /x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.Remove(key)
	if _, err := os.Stat(yml); !os.IsNotExist(err) {
		t.Fatal("replica config survived Remove — credentials left on disk")
	}
}
