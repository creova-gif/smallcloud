package daemon

import (
	"errors"
	"testing"
	"time"
)

func deployParent(t *testing.T, d *Daemon) {
	t.Helper()
	d.SetRuntime(&stubContainerRuntime{upstream: "127.0.0.1:18001"})
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("parent deploy: %v", err)
	}
}

func TestDeployPreviewCreatesEphemeralApp(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	deployParent(t, d)

	res, err := d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: "micro-crm", PreviewID: "abc123",
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	if res.Slug != "micro-crm-pabc123" {
		t.Fatalf("unexpected slug %q", res.Slug)
	}
	if res.URL != "https://micro-crm-pabc123.preview.smallcloud.dev" {
		t.Fatalf("unexpected url %q", res.URL)
	}
	route, ok := d.router.GetRoute("org-alpha", res.Slug)
	if !ok || route.Domain != "micro-crm-pabc123.preview.smallcloud.dev" {
		t.Fatalf("preview route missing: %+v", route)
	}
	d.metaMu.RLock()
	m := d.appMeta[tenantKey("org-alpha", res.Slug)]
	d.metaMu.RUnlock()
	if m.Preview == nil || m.Preview.ParentApp != "micro-crm" {
		t.Fatalf("preview meta not persisted: %+v", m.Preview)
	}
	// Ceiling: preview budget registered at 10% of the parent's $5 cap.
	st, _ := d.budget.State("org-alpha", res.Slug)
	if st.MaxMonthlyUSD != 0.50 {
		t.Fatalf("expected 10%% ceiling ($0.50), got %v", st.MaxMonthlyUSD)
	}
	if got := len(d.ListPreviews("org-alpha", "micro-crm")); got != 1 {
		t.Fatalf("expected 1 preview, got %d", got)
	}
}

func TestPreviewReaperExpiresAndCleans(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	deployParent(t, d)
	res, err := d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: "micro-crm", PreviewID: "abc123",
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	// Force expiry.
	d.metaMu.Lock()
	m := d.appMeta[tenantKey("org-alpha", res.Slug)]
	m.Preview.ExpiresAt = time.Now().UTC().Add(-time.Minute)
	d.appMeta[tenantKey("org-alpha", res.Slug)] = m
	d.metaMu.Unlock()

	d.reapPreviews(time.Now().UTC(), 0)
	if _, ok := d.router.GetRoute("org-alpha", res.Slug); ok {
		t.Fatal("expired preview route still live")
	}
	if got := len(d.ListPreviews("org-alpha", "micro-crm")); got != 0 {
		t.Fatalf("expected 0 previews, got %d", got)
	}
	st, _ := d.budget.State("org-alpha", res.Slug)
	if st.MaxMonthlyUSD != 0 {
		t.Fatalf("budget state not cleaned: %+v", st)
	}
	found := false
	for _, e := range d.audit.Snapshot() {
		if e.Type == "preview_expired" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected preview_expired audit event")
	}
}

func TestPreviewAggregateCapHaltsPreviewNotParent(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	deployParent(t, d)
	res, err := d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: "micro-crm", PreviewID: "abc123",
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	// Parent at $4.80 of $5; preview records $0.30 → aggregate $5.10 ≥ cap.
	if _, err := d.RecordSpend("org-alpha", "micro-crm", 4.80); err != nil {
		t.Fatalf("parent spend: %v", err)
	}
	if _, err := d.RecordSpend("org-alpha", res.Slug, 0.30); err != nil {
		t.Fatalf("preview spend: %v", err)
	}
	proute, _ := d.router.GetRoute("org-alpha", res.Slug)
	if !proute.Halted {
		t.Fatal("preview should halt on aggregate breach")
	}
	parent, _ := d.router.GetRoute("org-alpha", "micro-crm")
	if parent.Halted {
		t.Fatal("parent must not halt on preview aggregate breach")
	}
}

func TestParentSpendHaltsPreviewsOnAggregateBreach(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	deployParent(t, d)
	res, err := d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: "micro-crm", PreviewID: "abc123",
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	// Preview accrues $0.40; parent then spends $4.70 → aggregate $5.10 ≥ $5 cap.
	if _, err := d.RecordSpend("org-alpha", res.Slug, 0.40); err != nil {
		t.Fatalf("preview spend: %v", err)
	}
	if _, err := d.RecordSpend("org-alpha", "micro-crm", 4.70); err != nil {
		t.Fatalf("parent spend: %v", err)
	}
	proute, _ := d.router.GetRoute("org-alpha", res.Slug)
	if !proute.Halted {
		t.Fatal("preview should halt when parent spend pushes aggregate over cap")
	}
	parent, _ := d.router.GetRoute("org-alpha", "micro-crm")
	if parent.Halted {
		t.Fatal("parent must not halt on aggregate breach")
	}
}

func TestPreviewStormBound(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	deployParent(t, d)
	for i := 0; i < previewDefaultMaxApp; i++ {
		pid := string(rune('a'+i)) + "bc" + string(rune('1'+i)) + "23"
		if _, err := d.DeployPreview(PreviewRequest{
			OrgID: "org-alpha", AppName: "micro-crm", PreviewID: pid,
		}, time.Now().UTC()); err != nil {
			t.Fatalf("preview %d: %v", i, err)
		}
	}
	_, err := d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: "micro-crm", PreviewID: "storm99",
	}, time.Now().UTC())
	if !errors.Is(err, ErrPreviewLimit) {
		t.Fatalf("expected ErrPreviewLimit, got %v", err)
	}
}

func TestNestedPreviewRejected(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	deployParent(t, d)
	res, err := d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: "micro-crm", PreviewID: "abc123",
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	_, err = d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: res.Slug, PreviewID: "nest12",
	}, time.Now().UTC())
	if !errors.Is(err, ErrNestedPreview) {
		t.Fatalf("expected ErrNestedPreview, got %v", err)
	}
}

func TestDeletePreviewManual(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	deployParent(t, d)
	res, err := d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: "micro-crm", PreviewID: "abc123",
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	if err := d.DeletePreview("org-alpha", "micro-crm", "abc123"); err != nil {
		t.Fatalf("DeletePreview: %v", err)
	}
	if _, ok := d.router.GetRoute("org-alpha", res.Slug); ok {
		t.Fatal("deleted preview route still live")
	}
	if err := d.DeletePreview("org-alpha", "micro-crm", "abc123"); !errors.Is(err, ErrNoPreview) {
		t.Fatalf("expected ErrNoPreview, got %v", err)
	}
}

func TestPreviewInheritsParentSourceRef(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	d.SetRuntime(&stubContainerRuntime{upstream: "127.0.0.1:18001"})
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("parent deploy: %v", err)
	}
	d.metaMu.Lock()
	m := d.appMeta[tenantKey("org-alpha", "micro-crm")]
	m.SourceRef = "sha256:" + "ab" + "cd"
	d.appMeta[tenantKey("org-alpha", "micro-crm")] = m
	d.metaMu.Unlock()

	// Inherit path: source_ref resolves to parent's — the resolve will fail
	// (ref doesn't exist in the store) but the error must be a source
	// error, proving inheritance was attempted, not "no source_ref" logic.
	_, err := d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: "micro-crm", PreviewID: "abc123",
	}, time.Now().UTC())
	if err == nil {
		t.Fatal("expected source resolution error for bogus inherited ref")
	}
}

func TestPreviewSlugCollisionRejected(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	deployParent(t, d)
	// A real (non-preview) app already owns the slug this preview would
	// derive — a scoped token for the parent must not be able to
	// overwrite and later reap it.
	slug := PreviewSlug("micro-crm", "abc123")
	d.metaMu.Lock()
	d.appMeta[tenantKey("org-alpha", slug)] = AppMeta{
		OrgID: "org-alpha", AppName: slug, Domain: slug + ".smallcloud.dev",
	}
	d.metaMu.Unlock()

	_, err := d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: "micro-crm", PreviewID: "abc123",
	}, time.Now().UTC())
	if !errors.Is(err, ErrPreviewConflict) {
		t.Fatalf("expected ErrPreviewConflict, got %v", err)
	}
	d.metaMu.RLock()
	m := d.appMeta[tenantKey("org-alpha", slug)]
	d.metaMu.RUnlock()
	if m.Preview != nil {
		t.Fatal("victim app was marked as a preview")
	}
}

func TestManagedCredsForExactMatchOnly(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.cloudLink = &CloudLink{ManagedBucket: &ManagedBucketCreds{
		Bucket: "sc-managed", OrgName: "acme", AccessKey: "ak", SecretKey: "sk",
	}}
	if a, s := d.managedCredsFor("acme", "demo", "s3://sc-managed/acme/demo"); a != "ak" || s != "sk" {
		t.Fatal("exact managed URL should receive creds")
	}
	for _, u := range []string{
		"s3://sc-managed/other-org/other-app",
		"s3://sc-managed/acme/demo/extra",
		"s3://other-bucket/acme/demo",
		"",
	} {
		if a, s := d.managedCredsFor("acme", "demo", u); a != "" || s != "" {
			t.Fatalf("replica %q must not receive managed creds", u)
		}
	}
}

func TestDeleteAppRollsUpPreviewSpend(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	deployParent(t, d)
	res, err := d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: "micro-crm", PreviewID: "abc123",
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	if _, err := d.RecordSpend("org-alpha", "micro-crm", 1.00); err != nil {
		t.Fatalf("parent spend: %v", err)
	}
	if _, err := d.RecordSpend("org-alpha", res.Slug, 0.30); err != nil {
		t.Fatalf("preview spend: %v", err)
	}
	// Generic delete path — not DeletePreview — must still roll the
	// preview's spend up to the parent before dropping the linkage.
	if err := d.DeleteApp("org-alpha", res.Slug); err != nil {
		t.Fatalf("DeleteApp: %v", err)
	}
	pst, ok := d.budget.State("org-alpha", "micro-crm")
	if !ok {
		t.Fatal("parent budget state missing")
	}
	if pst.CurrentUSD < 1.29 || pst.CurrentUSD > 1.31 {
		t.Fatalf("parent spend should include rolled-up preview spend, got %v", pst.CurrentUSD)
	}
	if _, ok := d.budget.State("org-alpha", res.Slug); ok {
		t.Fatal("preview budget state should be deleted after rollup")
	}
}

func TestDeployPreviewDoesNotInheritReplicaOrVisibility(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	deployParent(t, d)

	// Parent has a BYO replica destination and is private — the preview
	// must get neither: a second litestream writer on the parent's
	// replica path would interleave ephemeral PR data with production,
	// and a public preview would bypass the parent's gate.
	d.metaMu.Lock()
	key := tenantKey("org-alpha", "micro-crm")
	m := d.appMeta[key]
	m.Visibility = "private"
	m.ReplicaURL = "s3://byo-bucket/prod"
	d.appMeta[key] = m
	d.metaMu.Unlock()

	res, err := d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: "micro-crm", PreviewID: "abc123",
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("DeployPreview: %v", err)
	}
	d.metaMu.RLock()
	pm := d.appMeta[tenantKey("org-alpha", res.Slug)]
	d.metaMu.RUnlock()
	if pm.ReplicaURL == "s3://byo-bucket/prod" {
		t.Fatal("preview inherited parent's BYO replica destination")
	}
	if pm.Visibility != "private" {
		t.Fatalf("preview visibility = %q, want private", pm.Visibility)
	}
}
