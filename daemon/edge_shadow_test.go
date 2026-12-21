package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func shadowTestDaemon(t *testing.T) *Daemon {
	t.Helper()
	dir := t.TempDir()
	d := NewDaemon(filepath.Join(dir, "cgroups"), filepath.Join(dir, "replicas"))
	d.SetStateDir(dir, 1<<20)
	t.Cleanup(func() {
		if s := d.edgeReplicas(); s != nil {
			s.Shutdown()
		}
	})
	return d
}

func TestReplicaWantsSnapshot(t *testing.T) {
	d := shadowTestDaemon(t)
	key := tenantKey("acme", "web")

	// Primary app: read_replicas on, managed bucket configured → want
	// advertises repo (via binding), SHA, replica URL, managed flag.
	d.cloudMu.Lock()
	d.cloudLink = &CloudLink{ManagedBucket: &ManagedBucketCreds{
		Bucket: "bk", OrgName: "acme",
	}}
	d.cloudMu.Unlock()
	d.bindingsMu.Lock()
	d.bindings["acme/web"] = RepoBinding{Repo: "acme/web", OrgID: "acme", AppName: "web"}
	d.bindingsMu.Unlock()

	d.metaMu.Lock()
	d.appMeta[key] = AppMeta{
		OrgID: "acme", AppName: "web", ReadReplicas: true,
		ReplicaURL: "s3://bk/acme/web", CommitSHA: "deadbeef",
	}
	// A shadow twin of the same app → status channel, never a want.
	d.appMeta[tenantKey("acme", "web-ro")] = AppMeta{
		OrgID: "acme", AppName: "web-ro", Shadow: true, ReadReplicas: true,
	}
	// Preview + non-replica apps stay out of both channels.
	d.appMeta[tenantKey("acme", "prev")] = AppMeta{
		OrgID: "acme", AppName: "prev", ReadReplicas: true,
		Preview: &PreviewMeta{},
	}
	d.appMeta[tenantKey("acme", "plain")] = AppMeta{OrgID: "acme", AppName: "plain"}
	d.metaMu.Unlock()

	// Fake a serving shadow status for web-ro.
	if s := d.edgeReplicas(); s != nil {
		s.mu.Lock()
		s.reps[tenantKey("acme", "web-ro")] = &edgeReplica{
			key: tenantKey("acme", "web-ro"), state: "serving",
			lastSyncAt: time.Now(),
		}
		s.mu.Unlock()
	}

	wants, statuses, demoted := d.replicaWantsSnapshot()
	if len(demoted) != 0 {
		t.Fatalf("unexpected demotion acks: %+v", demoted)
	}
	if len(wants) != 1 {
		t.Fatalf("wants=%+v", wants)
	}
	w := wants[0]
	if w.Org != "acme" || w.App != "web" || !w.ReadReplica || w.Repo != "acme/web" ||
		w.SHA != "deadbeef" || !w.Managed {
		t.Fatalf("want: %+v", w)
	}
	if w.ReplicaURL != "s3://bk/acme/web" {
		t.Fatalf("replica_url: %q", w.ReplicaURL)
	}
	if len(statuses) != 1 || statuses[0].App != "web-ro" || statuses[0].State != "serving" {
		t.Fatalf("statuses: %+v", statuses)
	}
}

func TestReplicaWantsSnapshotBYONotManaged(t *testing.T) {
	d := shadowTestDaemon(t)
	d.metaMu.Lock()
	d.appMeta[tenantKey("acme", "web")] = AppMeta{
		OrgID: "acme", AppName: "web", ReadReplicas: true,
		ReplicaURL: "s3://my-own-bucket/db", CommitSHA: "abc",
	}
	d.metaMu.Unlock()
	wants, _, _ := d.replicaWantsSnapshot()
	if len(wants) != 1 || wants[0].Managed {
		t.Fatalf("BYO replica_url must report managed=false: %+v", wants)
	}
}

func TestApplyReplicaAssignmentGuards(t *testing.T) {
	d := shadowTestDaemon(t)
	ctx := context.Background()

	// Missing deploy spec → skipped, nothing persisted.
	d.applyReplicaAssignment(ctx, cpReplicaAssignment{
		Org: "acme", App: "web", Repo: "acme/web", SHA: "abc",
	})
	if _, ok := d.appMeta[tenantKey("acme", "web")]; ok {
		t.Fatal("assignment without deploy_spec must not deploy")
	}

	// Spec but no gitops source → skipped honestly.
	spec, _ := json.Marshal(AppMeta{OrgID: "acme", AppName: "web"})
	d.applyReplicaAssignment(ctx, cpReplicaAssignment{
		Org: "acme", App: "web", DeploySpec: spec,
	})
	if _, ok := d.appMeta[tenantKey("acme", "web")]; ok {
		t.Fatal("assignment without repo/sha must not deploy")
	}
}

func TestRemoveShadow(t *testing.T) {
	d := shadowTestDaemon(t)
	key := tenantKey("acme", "web")
	d.metaMu.Lock()
	d.appMeta[key] = AppMeta{OrgID: "acme", AppName: "web", Shadow: true, ReadReplicas: true}
	d.metaMu.Unlock()
	if s := d.edgeReplicas(); s != nil {
		s.mu.Lock()
		s.reps[key] = &edgeReplica{key: key, state: "serving"}
		s.mu.Unlock()
	}

	d.removeShadow(key)
	if _, ok := d.appMeta[key]; ok {
		t.Fatal("shadow meta survived removeShadow")
	}
	if s := d.edgeReplicas(); s != nil && s.Status(key) != nil {
		t.Fatal("supervisor entry survived removeShadow")
	}
}

func TestHandleDeploySpec(t *testing.T) {
	d := shadowTestDaemon(t)
	d.metaMu.Lock()
	d.appMeta[tenantKey("acme", "web")] = AppMeta{
		OrgID: "acme", AppName: "web", Env: map[string]string{"K": "v"},
	}
	d.appMeta[tenantKey("acme", "shadow")] = AppMeta{
		OrgID: "acme", AppName: "shadow", Shadow: true,
	}
	d.metaMu.Unlock()

	get := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/internal/deploy-spec?"+query, nil)
		rec := httptest.NewRecorder()
		d.handleDeploySpec(rec, req)
		return rec
	}

	// Real app → deploy_spec payload.
	rec := get("org_id=acme&app_name=web")
	if rec.Code != http.StatusOK {
		t.Fatalf("deploy-spec: %d %s", rec.Code, rec.Body)
	}
	var body struct {
		DeploySpec AppMeta `json:"deploy_spec"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.DeploySpec.Env["K"] != "v" {
		t.Fatalf("spec env: %+v", body.DeploySpec.Env)
	}

	// Shadow and missing apps → 404 (a replica must not re-advertise
	// itself as a spec source).
	for _, q := range []string{"org_id=acme&app_name=shadow", "org_id=acme&app_name=ghost", "org_id=&app_name="} {
		if rec := get(q); rec.Code == http.StatusOK {
			t.Fatalf("%s: expected non-200, got %d", q, rec.Code)
		}
	}
}
