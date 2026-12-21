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
