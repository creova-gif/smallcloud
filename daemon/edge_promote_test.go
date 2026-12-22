package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// promoteTestDaemon builds a state-dir-bound daemon with a recording
// runtime and a fake litestream binary — enough surface for the P3b
// promote/demote paths without docker or a real litestream.
func promoteTestDaemon(t *testing.T) (*Daemon, string, *stubContainerRuntime) {
	t.Helper()
	dir := t.TempDir()
	d := NewDaemon(filepath.Join(dir, "cgroups"), filepath.Join(dir, "replicas"))
	d.SetStateDir(dir, 1<<20)
	rt := &stubContainerRuntime{upstream: "127.0.0.1:18999"}
	d.SetRuntime(rt)
	t.Cleanup(func() {
		if s := d.edgeReplicas(); s != nil {
			s.Shutdown()
		}
		if r := d.replicas(); r != nil {
			r.Shutdown()
		}
	})
	return d, dir, rt
}

func auditHas(d *Daemon, typ string) bool {
	for _, e := range d.audit.Snapshot() {
		if e.Type == typ {
			return true
		}
	}
	return false
}

// seedShadow installs a shadow meta + halted-able supervisor entry with
// a restored DB, the state promoteShadow expects to find.
func seedShadow(t *testing.T, d *Daemon, dir string) (key, dbPath string) {
	t.Helper()
	key = tenantKey("acme", "web")
	dbDir := filepath.Join(dir, "replicas", "edge", "acme", "web")
	if err := os.MkdirAll(dbDir, 0o750); err != nil {
		t.Fatal(err)
	}
	dbPath = filepath.Join(dbDir, "app.db")
	if err := os.WriteFile(dbPath, []byte("restored-generation"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.metaMu.Lock()
	d.appMeta[key] = AppMeta{
		OrgID: "acme", AppName: "web", Shadow: true, ReadReplicas: true,
		ReplicaURL: "s3://bk/acme/web", SQLitePath: "/data/app.db",
		AppDir: dir, CommitSHA: "abc1234deadbeef", Repo: "acme/web",
		Domain: "web.acme.test", Env: map[string]string{"K": "v"},
		CPUMillicores: 500, MemoryMB: 256, Healthcheck: "/health",
		SyncMs: 1000, MaxMonthlyUSD: 10, AlertAtPct: 80,
	}
	d.metaMu.Unlock()
	s := d.edgeReplicas()
	s.mu.Lock()
	s.reps[key] = &edgeReplica{
		key: key, orgID: "acme", appName: "web", state: "serving",
		dbPath: dbPath, port: 18999,
		ymlPath: filepath.Join(dir, "state", "edge", key+".yml"),
	}
	s.mu.Unlock()
	return key, dbPath
}

func TestPromoteShadowFlipsToWriter(t *testing.T) {
	d, dir, rt := promoteTestDaemon(t)
	key, dbPath := seedShadow(t, d, dir)

	// The promoted node replicates the DB it now owns.
	d.replicas().SetBin(fakeLitestream(t, dir))

	d.applyReplicaAssignment(context.Background(), cpReplicaAssignment{
		Org: "acme", App: "web", Repo: "acme/web",
		SHA: "abc1234deadbeef", ReplicaURL: "s3://bk/acme/web",
		State: "fenced", FenceToken: "fence_1",
	})

	// RW container on the shadow's port against the restored DB.
	rt.mu.Lock()
	if len(rt.started) != 1 {
		rt.mu.Unlock()
		t.Fatalf("expected 1 container start, got %d", len(rt.started))
	}
	spec := rt.started[0]
	rt.mu.Unlock()
	if spec.ReleaseID != "promoted-abc1234" {
		t.Fatalf("release id %q", spec.ReleaseID)
	}
	if spec.Port != 18999 || spec.SQLiteHostPath != dbPath {
		t.Fatalf("spec port=%d db=%q", spec.Port, spec.SQLiteHostPath)
	}
	if spec.Env["K"] != "v" {
		t.Fatalf("env not carried: %+v", spec.Env)
	}

	// Meta flipped: shadow cleared, fence + promoted DB recorded.
	d.metaMu.RLock()
	m := d.appMeta[key]
	d.metaMu.RUnlock()
	if m.Shadow || !m.Promoted || m.PromoteFence != "fence_1" || m.PromotedDBPath != dbPath {
		t.Fatalf("meta: %+v", m)
	}
	if m.CommitSHA != "abc1234deadbeef" {
		t.Fatalf("sha not advanced: %q", m.CommitSHA)
	}

	// Route taken on the declared domain.
	route, ok := d.router.GetRoute("acme", "web")
	if !ok || route.ActiveReleaseID != "promoted-abc1234" || route.Domain != "web.acme.test" {
		t.Fatalf("route: %+v ok=%v", route, ok)
	}

	// Supervisor entry halted; wants report echoes the fence token.
	if st := d.edgeReplicas().Status(key); st == nil || st.State != "halted" {
		t.Fatalf("edge status: %+v", st)
	}
	wants, statuses, demoted := d.replicaWantsSnapshot()
	if len(statuses) != 0 || len(demoted) != 0 || len(wants) != 1 {
		t.Fatalf("wants=%+v statuses=%+v demoted=%+v", wants, statuses, demoted)
	}
	if wants[0].FenceToken != "fence_1" || !wants[0].ReadReplica {
		t.Fatalf("want: %+v", wants[0])
	}

	// Promotion registered the writer's budget cap.
	if st, err := d.Status("acme", "web"); err != nil || st.Budget.MaxMonthlyUSD != 10 {
		t.Fatalf("status/budget: %+v err=%v", st, err)
	}
	if !auditHas(d, "edge_promoted") {
		t.Fatal("missing edge_promoted audit")
	}
}

func TestPromoteShadowFailureRestoresROAndAuditsOnce(t *testing.T) {
	d, dir, _ := promoteTestDaemon(t)
	key, _ := seedShadow(t, d, dir)

	// The rollback path (restartEdgeReplica) is edge-reads gated and
	// restores into the hostdata dir — both must exist for the RO
	// container restart to be observable.
	t.Setenv("SMALLCLOUD_EDGE_READS", "1")
	fixture := filepath.Join(dir, "fixture.db")
	if err := os.WriteFile(fixture, []byte("gen"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMALLCLOUD_LITESTREAM_BIN", fakeLitestreamBin(t, fixture))
	if err := os.MkdirAll(filepath.Join(dir, "replicas", "hostdata", "acme", "web"), 0o750); err != nil {
		t.Fatal(err)
	}

	// Force the container start to fail — promote must roll back to the
	// RO shadow and audit the failure exactly once per fence.
	rt := &stubContainerRuntime{startErr: context.DeadlineExceeded}
	d.SetRuntime(rt)

	assign := cpReplicaAssignment{
		Org: "acme", App: "web", Repo: "acme/web", SHA: "abc1234deadbeef",
		State: "fenced", FenceToken: "fence_bad",
	}
	d.applyReplicaAssignment(context.Background(), assign)
	d.applyReplicaAssignment(context.Background(), assign) // poll retry

	d.metaMu.RLock()
	m := d.appMeta[key]
	d.metaMu.RUnlock()
	if !m.Shadow || m.Promoted {
		t.Fatalf("meta after failed promote: %+v", m)
	}
	// Rollback restarted the RO replica container (async restore loop —
	// the "-ro" start lands once the fake restore produces a generation).
	waitFor(t, "RO container restart", func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		for _, s := range rt.started {
			if strings.HasSuffix(s.ReleaseID, "-ro") {
				return true
			}
		}
		return false
	})
	fails := 0
	for _, e := range d.audit.Snapshot() {
		if e.Type == "edge_promote_failed" {
			fails++
		}
	}
	if fails != 1 {
		t.Fatalf("edge_promote_failed count=%d, want 1 (dedup per fence)", fails)
	}
}

func TestPromoteShadowGuards(t *testing.T) {
	d, dir, _ := promoteTestDaemon(t)
	key, _ := seedShadow(t, d, dir)

	// Not a shadow → never promotes.
	d.applyReplicaAssignment(context.Background(), cpReplicaAssignment{
		Org: "acme", App: "ghost", State: "fenced", FenceToken: "f1",
	})
	// Shadow but empty restored DB → error path, meta stays shadow.
	dbDir := filepath.Join(dir, "replicas", "edge", "acme", "empty")
	_ = os.MkdirAll(dbDir, 0o750)
	emptyPath := filepath.Join(dbDir, "app.db")
	_ = os.WriteFile(emptyPath, nil, 0o600)
	s := d.edgeReplicas()
	s.mu.Lock()
	s.reps[tenantKey("acme", "empty")] = &edgeReplica{
		key: tenantKey("acme", "empty"), orgID: "acme", appName: "empty",
		state: "serving", dbPath: emptyPath, port: 18998,
	}
	s.mu.Unlock()
	d.metaMu.Lock()
	d.appMeta[tenantKey("acme", "empty")] = AppMeta{
		OrgID: "acme", AppName: "empty", Shadow: true, ReadReplicas: true,
		ReplicaURL: "s3://bk/acme/empty", SQLitePath: "/data/app.db",
	}
	d.metaMu.Unlock()
	d.applyReplicaAssignment(context.Background(), cpReplicaAssignment{
		Org: "acme", App: "empty", State: "fenced", FenceToken: "f2",
	})

	d.metaMu.RLock()
	m := d.appMeta[key]
	em := d.appMeta[tenantKey("acme", "empty")]
	d.metaMu.RUnlock()
	if m.Promoted || !m.Shadow {
		t.Fatalf("unrelated shadow touched: %+v", m)
	}
	if em.Promoted || !em.Shadow {
		t.Fatalf("empty-db shadow promoted: %+v", em)
	}
}

func TestApplyReplicaDemotionStopsWriter(t *testing.T) {
	d, dir, rt := promoteTestDaemon(t)
	key := tenantKey("acme", "web")

	// Primary app with route + litestream child + meta.
	d.router.SwapRoute("acme", "web", "web.acme.test", "rel-1", "127.0.0.1:18001")
	d.replicas().SetBin(fakeLitestream(t, dir))
	d.replicas().Start(key, ReplicaSpec{
		DBPath:     filepath.Join(dir, "replicas", "hostdata", "acme", "web", "app.db"),
		ReplicaURL: "s3://bk/acme/web", SyncMs: 1000,
	})
	d.metaMu.Lock()
	d.appMeta[key] = AppMeta{
		OrgID: "acme", AppName: "web", ReadReplicas: true,
		ReplicaURL: "s3://bk/acme/web", SQLitePath: "/data/app.db",
		SyncMs: 1000, CommitSHA: "abc1234deadbeef",
	}
	d.metaMu.Unlock()

	// Demoted DB restore uses the fake litestream (copy fixture → db);
	// the hostdata parent exists on real deploys — create it here.
	if err := os.MkdirAll(filepath.Join(dir, "replicas", "hostdata", "acme", "web"), 0o750); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(dir, "fixture.db")
	if err := os.WriteFile(fixture, []byte("restored"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMALLCLOUD_LITESTREAM_BIN", fakeLitestreamBin(t, fixture))

	d.applyReplicaDemotion(context.Background(), cpReplicaDemotion{
		Org: "acme", App: "web", FenceToken: "fence_9",
	})

	d.metaMu.RLock()
	m := d.appMeta[key]
	d.metaMu.RUnlock()
	if !m.Demoted || m.DemoteFence != "fence_9" {
		t.Fatalf("meta: %+v", m)
	}
	if _, ok := d.router.GetRoute("acme", "web"); ok {
		t.Fatal("route survived demotion")
	}
	rt.mu.Lock()
	stoppedRel := false
	for _, s := range rt.stopped {
		if strings.HasSuffix(s, "/rel-1") {
			stoppedRel = true
		}
	}
	rt.mu.Unlock()
	if !stoppedRel {
		t.Fatal("active release container not stopped")
	}
	if d.replicas().Status(key) != nil {
		t.Fatal("litestream child survived demotion")
	}
	// Restored copy landed at the hostdata path.
	restored := filepath.Join(dir, "replicas", "hostdata", "acme", "web", "app.db")
	if b, err := os.ReadFile(restored); err != nil || string(b) != "restored" {
		t.Fatalf("restored db: %q err=%v", b, err)
	}
	// Wants snapshot acks the demotion and drops the want.
	wants, _, demoted := d.replicaWantsSnapshot()
	if len(wants) != 0 || len(demoted) != 1 || demoted[0].App != "web" {
		t.Fatalf("wants=%+v demoted=%+v", wants, demoted)
	}
	if !auditHas(d, "edge_demoted") {
		t.Fatal("missing edge_demoted audit")
	}

	// Idempotent: second directive is a no-op.
	d.applyReplicaDemotion(context.Background(), cpReplicaDemotion{
		Org: "acme", App: "web", FenceToken: "fence_9",
	})
	demotedCount := 0
	for _, e := range d.audit.Snapshot() {
		if e.Type == "edge_demoted" {
			demotedCount++
		}
	}
	if demotedCount != 1 {
		t.Fatalf("edge_demoted count=%d, want 1", demotedCount)
	}
}

// A promoted meta demoted while its route is missing (promote's
// SwapRoute failed — e.g. unreachable Caddy admin) must still stop the
// promoted-<sha> writer container: the route-pair stop loop never
// runs, and the RW container otherwise survives as a zombie writer
// that also collides with the next failback's container name.
func TestApplyReplicaDemotionStopsPromotedContainerWithoutRoute(t *testing.T) {
	d, dir, rt := promoteTestDaemon(t)
	key := tenantKey("acme", "web")

	d.metaMu.Lock()
	d.appMeta[key] = AppMeta{
		OrgID: "acme", AppName: "web", Promoted: true, PromoteFence: "fence_old",
		CommitSHA: "abc1234deadbeef", Domain: "web.acme.test",
		PromotedDBPath: filepath.Join(dir, "replicas", "edge", "acme", "web", "app.db"),
	}
	d.metaMu.Unlock()
	// No SwapRoute — mirrors the staging promote whose route apply
	// failed against the sink admin.

	if err := os.MkdirAll(filepath.Join(dir, "replicas", "hostdata", "acme", "web"), 0o750); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(dir, "fixture.db")
	if err := os.WriteFile(fixture, []byte("restored"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SMALLCLOUD_LITESTREAM_BIN", fakeLitestreamBin(t, fixture))

	d.applyReplicaDemotion(context.Background(), cpReplicaDemotion{
		Org: "acme", App: "web", FenceToken: "fence_new",
	})

	rt.mu.Lock()
	stopped := append([]string(nil), rt.stopped...)
	rt.mu.Unlock()
	want := "acme/web/promoted-abc1234"
	found := false
	for _, s := range stopped {
		if s == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("promoted container not stopped; stopped=%v", stopped)
	}
	d.metaMu.RLock()
	m := d.appMeta[key]
	d.metaMu.RUnlock()
	if !m.Demoted {
		t.Fatalf("meta not demoted: %+v", m)
	}
}

func TestHandleInternalDemote(t *testing.T) {
	d, dir, _ := promoteTestDaemon(t)
	key := tenantKey("acme", "web")
	d.metaMu.Lock()
	d.appMeta[key] = AppMeta{
		OrgID: "acme", AppName: "web", ReadReplicas: true,
		ReplicaURL: "s3://bk/acme/web", SQLitePath: "/data/app.db",
	}
	d.metaMu.Unlock()
	t.Setenv("SMALLCLOUD_LITESTREAM_BIN", fakeLitestreamBin(t, filepath.Join(dir, "fx.db")))

	// JSON body form — what CP's relay sends.
	body, _ := json.Marshal(map[string]string{
		"org_id": "acme", "app_name": "web", "fence_token": "fence_http",
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/internal/demote", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	d.handleInternalDemote(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("demote: %d %s", rec.Code, rec.Body)
	}
	d.metaMu.RLock()
	m := d.appMeta[key]
	d.metaMu.RUnlock()
	if !m.Demoted || m.DemoteFence != "fence_http" {
		t.Fatalf("meta: %+v", m)
	}

	// Malformed body → 400, meta untouched.
	req = httptest.NewRequest(http.MethodPost, "/v1/internal/demote",
		strings.NewReader("{not json"))
	rec = httptest.NewRecorder()
	d.handleInternalDemote(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed body: %d", rec.Code)
	}

	// Missing tenant → 400.
	req = httptest.NewRequest(http.MethodPost, "/v1/internal/demote?org_id=&app_name=", nil)
	rec = httptest.NewRecorder()
	d.handleInternalDemote(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty tenant: %d", rec.Code)
	}
}

func TestReconcileReplicasSkipsShadowAndDemoted(t *testing.T) {
	d, dir, _ := promoteTestDaemon(t)
	d.replicas().SetBin(fakeLitestream(t, dir))
	d.metaMu.Lock()
	d.appMeta[tenantKey("acme", "shadow")] = AppMeta{
		OrgID: "acme", AppName: "shadow", Shadow: true,
		ReplicaURL: "s3://bk/acme/web", SQLitePath: "/data/app.db",
	}
	d.appMeta[tenantKey("acme", "old")] = AppMeta{
		OrgID: "acme", AppName: "old", Demoted: true,
		ReplicaURL: "s3://bk/acme/web", SQLitePath: "/data/app.db",
	}
	d.appMeta[tenantKey("acme", "live")] = AppMeta{
		OrgID: "acme", AppName: "live", ReadReplicas: true,
		ReplicaURL: "s3://bk/acme/web", SQLitePath: "/data/app.db",
	}
	d.metaMu.Unlock()

	d.ReconcileReplicas()

	if d.replicas().Status(tenantKey("acme", "shadow")) != nil {
		t.Fatal("shadow meta spawned a replicate child — second writer risk")
	}
	if d.replicas().Status(tenantKey("acme", "old")) != nil {
		t.Fatal("demoted meta restarted replication")
	}
	if d.replicas().Status(tenantKey("acme", "live")) == nil {
		t.Fatal("live primary lost its replicate child")
	}
}
