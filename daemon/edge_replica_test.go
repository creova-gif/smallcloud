package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creova-gif/smallcloud/pkg/config"
)

func rtStartCount(rt *recordingRuntime) int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return len(rt.specs)
}

// fakeLitestreamBin writes a shell script that "restores" by copying a
// fixture file to the -o path — the test mutates the fixture to simulate
// new replica generations. Like real litestream it fails when no
// positional DB_PATH/REPLICA_URL argument is given.
func fakeLitestreamBin(t *testing.T, fixture string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "litestream")
	script := fmt.Sprintf("#!/bin/sh\nout=\"\"\npos=\"\"\nwhile [ $# -gt 0 ]; do\n  case \"$1\" in -o) out=\"$2\"; shift 2;; -config) shift 2;; *) pos=\"$1\"; shift;; esac\ndone\nif [ -z \"$pos\" ]; then echo \"Error: database path or replica URL required\" >&2; exit 1; fi\n[ -n \"$out\" ] && cp %q \"$out\"\nexit 0\n", fixture)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestEdgeReplicaSyncRestoresAndRestartsOnlyOnNewGeneration(t *testing.T) {
	dir := t.TempDir()
	fixture := filepath.Join(dir, "fixture.db")
	if err := os.WriteFile(fixture, []byte("gen-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := fakeLitestreamBin(t, fixture)
	rt := &recordingRuntime{}
	var released []int
	sup := NewEdgeReplicaSupervisor(filepath.Join(dir, "state"), filepath.Join(dir, "replica"),
		func(AuditEvent) {}, func(p int) { released = append(released, p) })
	sup.SetBin(bin)
	sup.intervalFor = func(int) time.Duration { return 30 * time.Millisecond }

	ctr := ContainerSpec{
		OrgID: "org", AppName: "app", ReleaseID: "rel-1-ro", AppDir: dir,
		Port: 18100, SQLitePath: "/data/app.db", SQLiteReadOnly: true,
	}
	spec := ReplicaSpec{DBPath: "/data/app.db", ReplicaURL: "file://" + dir + "/replica-store", SyncMs: 1000}
	st := sup.Start("org/app", "org", "app", spec, ctr, 18100, rt)
	if st.State == "missing_binary" || st.State == "no_replica" {
		t.Fatalf("unexpected state %s", st.State)
	}

	waitFor(t, "serving", func() bool {
		s := sup.Status("org/app")
		return s != nil && s.State == "serving" && s.Restores == 1
	})
	if rtStartCount(rt) != 1 {
		t.Fatalf("expected 1 container start, got %d", rtStartCount(rt))
	}
	st = *sup.Status("org/app")
	if st.RestoredAt == "" {
		t.Fatal("expected restored_at after first restore")
	}
	// Identical generation → no restart churn.
	time.Sleep(120 * time.Millisecond)
	if rtStartCount(rt) != 1 {
		t.Fatalf("identical replica restarted container: starts=%d", rtStartCount(rt))
	}
	// New generation → exactly one restart.
	if err := os.WriteFile(fixture, []byte("gen-2-longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "second restore", func() bool {
		s := sup.Status("org/app")
		return s != nil && s.Restores == 2
	})
	waitFor(t, "container restart", func() bool {
		return rtStartCount(rt) == 2
	})
	if got := sup.Status("org/app").State; got != "serving" {
		t.Fatalf("state=%s", got)
	}

	sup.Remove("org/app")
	if len(released) != 1 || released[0] != 18100 {
		t.Fatalf("released=%v", released)
	}
	if sup.Status("org/app") != nil {
		t.Fatal("status should be gone after Remove")
	}
}

func TestEdgeReplicaDeclaredStates(t *testing.T) {
	dir := t.TempDir()
	sup := NewEdgeReplicaSupervisor(filepath.Join(dir, "state"), filepath.Join(dir, "replica"),
		func(AuditEvent) {}, nil)
	// No replica_url → declared no_replica, no container.
	rt := &recordingRuntime{}
	st := sup.Start("org/app", "org", "app", ReplicaSpec{}, ContainerSpec{AppDir: dir}, 1, rt)
	if st.State != "no_replica" {
		t.Fatalf("state=%s", st.State)
	}
	if rtStartCount(rt) != 0 {
		t.Fatal("container must not start without replica_url")
	}
	// Missing binary → declared missing_binary (PATH emptied so LookPath fails).
	t.Setenv("PATH", dir)
	sup2 := NewEdgeReplicaSupervisor(filepath.Join(dir, "state2"), filepath.Join(dir, "replica2"),
		func(AuditEvent) {}, nil)
	st = sup2.Start("org/app", "org", "app",
		ReplicaSpec{DBPath: "/data/app.db", ReplicaURL: "file:///tmp/x"},
		ContainerSpec{AppDir: dir, SQLitePath: "/data/app.db"}, 1, rt)
	if st.State != "missing_binary" {
		t.Fatalf("state=%s", st.State)
	}
}

func TestEdgeReplicaConfigFlag(t *testing.T) {
	cfg, err := config.Parse(strings.NewReader(`
app.name = "demo"
app.org_id = "acme"
app.domain = "demo.example.com"
budget.max_monthly_usd = 10
budget.alert_at_pct = 80
budget.hard_stop = true
storage.read_replicas = true
storage.read_replica_max_lag_s = 45
`))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Storage.ReadReplicas {
		t.Fatal("read_replicas not parsed")
	}
	if cfg.Storage.ReadReplicaMaxLagS != 45 {
		t.Fatalf("read_replica_max_lag_s=%d", cfg.Storage.ReadReplicaMaxLagS)
	}
}

func TestEdgeReplicaReadUpstreamLagGuard(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(filepath.Join(dir, "cgroups"), filepath.Join(dir, "replicas"))
	d.SetStateDir(dir, 1<<20)
	defer d.edgeReplicas().Shutdown()

	key := tenantKey("org", "app")
	d.metaMu.Lock()
	d.appMeta[key] = AppMeta{OrgID: "org", AppName: "app", ReadReplicas: true}
	d.metaMu.Unlock()

	sup := d.edgeReplicas()
	// Fresh serving replica → eligible.
	sup.mu.Lock()
	sup.reps[key] = &edgeReplica{key: key, state: "serving",
		upstream: "127.0.0.1:19000", lastSyncAt: time.Now()}
	sup.mu.Unlock()
	up, ok := d.edgeReplicaReadUpstream("org", "app")
	if !ok || up != "127.0.0.1:19000" {
		t.Fatalf("fresh replica not eligible: up=%q ok=%v", up, ok)
	}

	// Stale beyond default 30s bound → falls back to primary.
	sup.mu.Lock()
	sup.reps[key].lastSyncAt = time.Now().Add(-45 * time.Second)
	sup.mu.Unlock()
	if _, ok := d.edgeReplicaReadUpstream("org", "app"); ok {
		t.Fatal("replica beyond max lag must not serve reads")
	}

	// App-level override widens the bound.
	d.metaMu.Lock()
	m := d.appMeta[key]
	m.ReadReplicaMaxLagS = 120
	d.appMeta[key] = m
	d.metaMu.Unlock()
	if _, ok := d.edgeReplicaReadUpstream("org", "app"); !ok {
		t.Fatal("replica within app-configured lag bound should serve reads")
	}

	// Non-serving states never route reads, regardless of freshness.
	for _, state := range []string{"syncing", "stale", "error", "missing_binary", "no_replica"} {
		sup.mu.Lock()
		sup.reps[key].state = state
		sup.reps[key].lastSyncAt = time.Now()
		sup.mu.Unlock()
		if _, ok := d.edgeReplicaReadUpstream("org", "app"); ok {
			t.Fatalf("state %s must not serve reads", state)
		}
	}

	// Signature reflects eligibility for the re-render guard.
	sig := d.edgeReplicaRouteSignature()
	if !strings.Contains(sig, "org/app=127.0.0.1:19000:false") && !strings.Contains(sig, "org/app=:false") {
		t.Fatalf("unexpected signature %q", sig)
	}
}

// survivingRuntime simulates a container that outlived a daemon restart:
// the supervisor has no in-memory record, but docker still has the
// same-name container running and holding the port.
type survivingRuntime struct {
	recordingRuntime
	mu      sync.Mutex
	events  []string
	stopped bool
}

func (r *survivingRuntime) Running(_ context.Context, _, _, _ string) (bool, error) {
	return !r.stopped, nil
}

func (r *survivingRuntime) Stop(_ context.Context, orgID, appName, releaseID string) error {
	r.mu.Lock()
	r.stopped = true
	r.events = append(r.events, "stop:"+releaseID)
	r.mu.Unlock()
	return nil
}

func (r *survivingRuntime) Start(ctx context.Context, spec ContainerSpec) (string, error) {
	r.mu.Lock()
	r.events = append(r.events, "start:"+spec.ReleaseID)
	r.mu.Unlock()
	return r.recordingRuntime.Start(ctx, spec)
}

func TestEdgeReplicaReplacesContainerSurvivingDaemonRestart(t *testing.T) {
	dir := t.TempDir()
	fixture := filepath.Join(dir, "fixture.db")
	if err := os.WriteFile(fixture, []byte("gen-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := fakeLitestreamBin(t, fixture)
	rt := &survivingRuntime{}
	sup := NewEdgeReplicaSupervisor(filepath.Join(dir, "state"), filepath.Join(dir, "replica"),
		func(AuditEvent) {}, nil)
	sup.SetBin(bin)
	sup.intervalFor = func(int) time.Duration { return time.Hour }

	ctr := ContainerSpec{
		OrgID: "org", AppName: "app", ReleaseID: "rel-1-ro", AppDir: dir,
		Port: 18100, SQLitePath: "/data/app.db", SQLiteReadOnly: true,
	}
	spec := ReplicaSpec{DBPath: "/data/app.db", ReplicaURL: "file://" + dir + "/replica-store", SyncMs: 1000}
	st := sup.Start("org/app", "org", "app", spec, ctr, 18100, rt)
	if st.State == "missing_binary" || st.State == "no_replica" {
		t.Fatalf("unexpected state %s", st.State)
	}
	waitFor(t, "serving after restart-adoption", func() bool {
		s := sup.Status("org/app")
		return s != nil && s.State == "serving"
	})
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.events) != 2 || rt.events[0] != "stop:rel-1-ro" || rt.events[1] != "start:rel-1-ro" {
		t.Fatalf("expected stop-then-start of surviving container, got %v", rt.events)
	}
}
