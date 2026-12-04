package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
// new replica generations.
func fakeLitestreamBin(t *testing.T, fixture string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "litestream")
	script := fmt.Sprintf("#!/bin/sh\nout=\"\"\nwhile [ $# -gt 0 ]; do\n  case \"$1\" in -o) out=\"$2\"; shift 2;; *) shift;; esac\ndone\n[ -n \"$out\" ] && cp %q \"$out\"\nexit 0\n", fixture)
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
`))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Storage.ReadReplicas {
		t.Fatal("read_replicas not parsed")
	}
}
