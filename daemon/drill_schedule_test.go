package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAppendDrillHistoryNewestFirstAndCapped(t *testing.T) {
	var h []DrillReceipt
	for i := 0; i < drillHistoryLimit+5; i++ {
		h = appendDrillHistory(h, DrillReceipt{AppName: "x", Detail: fmt.Sprintf("drill-%d", i)})
	}
	if len(h) != drillHistoryLimit {
		t.Fatalf("history len = %d, want %d", len(h), drillHistoryLimit)
	}
	// Newest receipt is first; oldest dropped.
	if h[0].Detail != fmt.Sprintf("drill-%d", drillHistoryLimit+4) {
		t.Fatalf("newest-first violated: %+v", h[0])
	}
}

func TestDrillScheduleFromEnv(t *testing.T) {
	t.Setenv("SMALLCLOUD_DRILL_INTERVAL", "")
	if d, err := DrillScheduleFromEnv(); err != nil || d != 0 {
		t.Fatalf("empty interval = %v, %v; want 0, nil", d, err)
	}
	t.Setenv("SMALLCLOUD_DRILL_INTERVAL", "24h")
	if d, err := DrillScheduleFromEnv(); err != nil || d.Hours() != 24 {
		t.Fatalf("24h = %v, %v", d, err)
	}
	for _, bad := range []string{"abc", "-1h", "0s"} {
		t.Setenv("SMALLCLOUD_DRILL_INTERVAL", bad)
		if _, err := DrillScheduleFromEnv(); err == nil {
			t.Fatalf("interval %q: expected error", bad)
		}
	}
}

func TestScheduledDrillTargets(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	cfg := sampleConfig()
	cfg.Storage.ReplicaURL = "s3://bucket/micro-crm"
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	// A no-replica app and a shadow replica must both be skipped.
	d.metaMu.Lock()
	d.appMeta["org-alpha/noreplica"] = AppMeta{OrgID: "org-alpha", AppName: "noreplica"}
	d.appMeta["org-alpha/shadowapp"] = AppMeta{OrgID: "org-alpha", AppName: "shadowapp", Shadow: true, ReplicaURL: "s3://b/x"}
	d.metaMu.Unlock()

	got := d.scheduledDrillTargets()
	if len(got) != 1 || got[0] != "org-alpha/micro-crm" {
		t.Fatalf("targets = %v, want [org-alpha/micro-crm]", got)
	}
}

func TestRunScheduledDrillsEmitsReceiptAndAuditsTrigger(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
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
	if _, err := d.storage.SyncWAL(cfg.App.OrgID, cfg.App.Name, cfg.Storage.SQLitePath); err != nil {
		t.Fatalf("sync wal: %v", err)
	}

	d.runScheduledDrills(context.Background())

	st, err := d.Status(cfg.App.OrgID, cfg.App.Name)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(st.DrillHistory) != 1 || st.LastDrill == nil {
		t.Fatalf("expected 1 history entry + last_drill, got %+v", st)
	}
	foundScheduled, foundManual := false, false
	for _, e := range d.audit.Snapshot() {
		if e.Type == "litestream_drill" && strings.Contains(e.Detail, "trigger=scheduled") {
			foundScheduled = true
		}
		if e.Type == "litestream_drill" && strings.Contains(e.Detail, "trigger=manual") {
			foundManual = true
		}
	}
	if !foundScheduled || foundManual {
		t.Fatalf("audit trigger markers: scheduled=%v manual=%v", foundScheduled, foundManual)
	}
}

func TestWALSyncIntervalFromEnv(t *testing.T) {
	t.Setenv("SMALLCLOUD_WAL_SYNC_INTERVAL", "")
	if d, err := WALSyncIntervalFromEnv(); err != nil || d != 0 {
		t.Fatalf("empty interval = %v, %v; want 0, nil", d, err)
	}
	t.Setenv("SMALLCLOUD_WAL_SYNC_INTERVAL", "5m")
	if d, err := WALSyncIntervalFromEnv(); err != nil || d.Minutes() != 5 {
		t.Fatalf("5m = %v, %v", d, err)
	}
	for _, bad := range []string{"abc", "-1h", "0s"} {
		t.Setenv("SMALLCLOUD_WAL_SYNC_INTERVAL", bad)
		if _, err := WALSyncIntervalFromEnv(); err == nil {
			t.Fatalf("interval %q: expected error", bad)
		}
	}
}

func TestRunWALSyncAllProducesSnapshotForDrill(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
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
	// Simulate a promoted node: the live DB lives under the replica
	// dir's edge subtree (securePromotedDBPath's allowed root), not the
	// hostdata backing path — only the promoted path can feed SyncWAL
	// (the staging rpo_bound_ms=-1 bug).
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
	meta := d.appMeta[key]
	meta.Promoted = true
	meta.PromotedDBPath = promotedPath
	meta.SQLitePath = ""
	d.appMeta[key] = meta
	d.metaMu.Unlock()

	before, err := d.storage.ListSnapshots(cfg.App.OrgID, cfg.App.Name)
	if err != nil {
		t.Fatalf("list snapshots: %v", err)
	}
	d.runWALSyncAll(context.Background())

	after, err := d.storage.ListSnapshots(cfg.App.OrgID, cfg.App.Name)
	if err != nil {
		t.Fatalf("list snapshots: %v", err)
	}
	// Deploy already snapshotted once via SQLitePath; the promoted-path
	// sync must add a second — without the PromotedDBPath fix this stays
	// at len(before).
	if len(after) != len(before)+1 {
		t.Fatalf("snapshots %d → %d, want +1 from promoted-path sync", len(before), len(after))
	}
}

func TestDrillFailureCountedAndAudited(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	cfg := sampleConfig()
	cfg.Storage.ReplicaURL = ""
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	before := d.drillFailCount.Load()
	if _, err := d.Drill(context.Background(), "org-alpha", "micro-crm"); err == nil {
		t.Fatal("expected ErrNoReplica")
	}
	if d.drillFailCount.Load() != before+1 {
		t.Fatalf("drillFailCount = %d, want %d", d.drillFailCount.Load(), before+1)
	}
	found := false
	for _, e := range d.audit.Snapshot() {
		if e.Type == "litestream_drill_failed" && strings.Contains(e.Detail, "trigger=manual") {
			found = true
		}
	}
	if !found {
		t.Fatal("expected litestream_drill_failed audit with trigger=manual")
	}
}
