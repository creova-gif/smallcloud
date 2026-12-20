package daemon

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// exportTarEntries returns the sorted member names of a tar.gz bundle.
func exportTarEntries(t *testing.T, bundlePath string) map[string]bool {
	t.Helper()
	f, err := os.Open(bundlePath)
	if err != nil {
		t.Fatalf("open bundle: %v", err)
	}
	defer f.Close()
	gzr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	names := make(map[string]bool)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		names[hdr.Name] = true
		if _, err := io.Copy(io.Discard, tr); err != nil {
			t.Fatalf("drain %q: %v", hdr.Name, err)
		}
	}
	return names
}

func exportTarFile(t *testing.T, bundlePath, name string) []byte {
	t.Helper()
	f, err := os.Open(bundlePath)
	if err != nil {
		t.Fatalf("open bundle: %v", err)
	}
	defer f.Close()
	gzr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gzr.Close()
	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			t.Fatalf("bundle missing %q", name)
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		if hdr.Name == name {
			data, err := io.ReadAll(tr)
			if err != nil {
				t.Fatalf("read %q: %v", name, err)
			}
			return data
		}
		if _, err := io.Copy(io.Discard, tr); err != nil {
			t.Fatalf("drain %q: %v", hdr.Name, err)
		}
	}
}

func TestExportOrgBundleRoundtrip(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	cfg := sampleConfig()

	if _, err := d.Deploy(cfg, "v1.0.0"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	sqliteSrc := filepath.Join(t.TempDir(), "crm.db")
	if err := os.WriteFile(sqliteSrc, []byte("replica-payload"), 0o600); err != nil {
		t.Fatalf("write sqlite src: %v", err)
	}
	if _, err := d.Storage().SyncWAL(cfg.App.OrgID, cfg.App.Name, sqliteSrc); err != nil {
		t.Fatalf("SyncWAL: %v", err)
	}
	if _, err := d.AddBinding("acme/widgets", cfg.App.OrgID, cfg.App.Name, "main"); err != nil {
		t.Fatalf("AddBinding: %v", err)
	}
	d.Audit().Record(AuditEvent{Type: "test_event", OrgID: cfg.App.OrgID, Detail: "marker"})

	bundlePath := filepath.Join(t.TempDir(), "export.tar.gz")
	manifest, err := ExportOrgBundle(d, cfg.App.OrgID, bundlePath)
	if err != nil {
		t.Fatalf("ExportOrgBundle: %v", err)
	}
	if manifest.OrgID != cfg.App.OrgID || manifest.Version != exportManifestVersion {
		t.Fatalf("manifest = %+v", manifest)
	}
	if len(manifest.Apps) != 1 || manifest.Apps[0].AppName != cfg.App.Name || !manifest.Apps[0].HasReplica {
		t.Fatalf("manifest apps = %+v", manifest.Apps)
	}
	if manifest.AuditEvents == 0 || manifest.Bindings != 1 {
		t.Fatalf("manifest counts audit=%d bindings=%d", manifest.AuditEvents, manifest.Bindings)
	}

	verified, err := VerifyExportBundle(bundlePath)
	if err != nil {
		t.Fatalf("VerifyExportBundle: %v", err)
	}
	if verified.OrgID != cfg.App.OrgID || len(verified.Apps) != 1 {
		t.Fatalf("verified = %+v", verified)
	}

	entries := exportTarEntries(t, bundlePath)
	for _, want := range []string{
		"manifest.json", "audit.jsonl", "bindings.json",
		"apps/" + cfg.App.Name + "/app.json",
		"apps/" + cfg.App.Name + "/backup/manifest.json",
		"apps/" + cfg.App.Name + "/backup/replica.db",
		"apps/" + cfg.App.Name + "/backup/replica.db.sha256",
	} {
		if !entries[want] {
			t.Fatalf("bundle missing %q (have %v)", want, entries)
		}
	}

	// audit.jsonl carries the org's events including our marker.
	auditRaw := exportTarFile(t, bundlePath, "audit.jsonl")
	if !strings.Contains(string(auditRaw), "test_event") {
		t.Fatal("audit.jsonl missing recorded event")
	}
	// bindings.json names the repo.
	bindRaw := exportTarFile(t, bundlePath, "bindings.json")
	if !strings.Contains(string(bindRaw), "acme/widgets") {
		t.Fatal("bindings.json missing repo binding")
	}
	// app.json carries the deploy-shaped config incl. org.
	appRaw := exportTarFile(t, bundlePath, "apps/"+cfg.App.Name+"/app.json")
	var meta AppMeta
	if err := json.Unmarshal(appRaw, &meta); err != nil {
		t.Fatalf("decode app.json: %v", err)
	}
	if meta.OrgID != cfg.App.OrgID || meta.AppName != cfg.App.Name {
		t.Fatalf("app.json tenant = %s/%s", meta.OrgID, meta.AppName)
	}

	// Export usage is scrapeable — the register's "measure export usage"
	// evidence for MOAT-SWITCH-03.
	h := d.HandlerWithAuth("secret")
	mreq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mreq.Header.Set("Authorization", "Bearer secret")
	mrec := httptest.NewRecorder()
	h.ServeHTTP(mrec, mreq)
	if mrec.Code != http.StatusOK {
		t.Fatalf("metrics status: %d", mrec.Code)
	}
	if !strings.Contains(mrec.Body.String(), "smallcloud_exports_total 1\n") {
		t.Fatalf("expected smallcloud_exports_total 1, got:\n%s", mrec.Body.String())
	}
}

func TestExportOrgBundleOrgIsolation(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	cfgA := sampleConfig()
	cfgB := sampleConfig()
	cfgB.App.Name = "other-app"
	cfgB.App.OrgID = "org-beta"
	cfgB.App.Domain = "other.smallcloud.dev"
	cfgB.App.Port = 8001
	cfgB.Storage.ReplicaURL = "gs://smallcloud-backups/org-beta/other-app"

	if _, err := d.Deploy(cfgA, "v1.0.0"); err != nil {
		t.Fatalf("deploy A: %v", err)
	}
	if _, err := d.Deploy(cfgB, "v1.0.0"); err != nil {
		t.Fatalf("deploy B: %v", err)
	}
	// A shadow replica of A must not appear as tenant data.
	d.metaMu.Lock()
	shadow := AppMeta{OrgID: cfgA.App.OrgID, AppName: "shadow-edge", Shadow: true}
	d.appMeta[tenantKey(shadow.OrgID, shadow.AppName)] = shadow
	d.metaMu.Unlock()
	d.Audit().Record(AuditEvent{Type: "beta_only", OrgID: "org-beta", Detail: "x"})

	bundlePath := filepath.Join(t.TempDir(), "export-a.tar.gz")
	manifest, err := ExportOrgBundle(d, cfgA.App.OrgID, bundlePath)
	if err != nil {
		t.Fatalf("ExportOrgBundle: %v", err)
	}
	if len(manifest.Apps) != 1 || manifest.Apps[0].AppName != cfgA.App.Name {
		t.Fatalf("apps leaked across orgs: %+v", manifest.Apps)
	}
	entries := exportTarEntries(t, bundlePath)
	if entries["apps/other-app/app.json"] || entries["apps/shadow-edge/app.json"] {
		t.Fatalf("foreign/shadow app dirs exported: %v", entries)
	}
	auditRaw := string(exportTarFile(t, bundlePath, "audit.jsonl"))
	if strings.Contains(auditRaw, "beta_only") {
		t.Fatal("audit.jsonl leaked org-beta events")
	}
}

func TestVerifyExportBundleRejectsBadArchives(t *testing.T) {
	dir := t.TempDir()

	// Missing manifest entirely.
	emptyPath := filepath.Join(dir, "empty.tar.gz")
	writeRawTarGz(t, emptyPath, map[string]string{"audit.jsonl": "{}\n"})
	if _, err := VerifyExportBundle(emptyPath); err == nil {
		t.Fatal("expected error for missing manifest.json")
	}

	// Path traversal entry must be rejected.
	travPath := filepath.Join(dir, "trav.tar.gz")
	writeRawTarGz(t, travPath, map[string]string{
		"manifest.json": `{"version":"1","org_id":"org-alpha","apps":[]}` + "\n",
		"../escape":     "x",
	})
	if _, err := VerifyExportBundle(travPath); err == nil {
		t.Fatal("expected error for traversal entry")
	}

	// Manifest declares an app whose app.json is absent.
	gapPath := filepath.Join(dir, "gap.tar.gz")
	writeRawTarGz(t, gapPath, map[string]string{
		"manifest.json": `{"version":"1","org_id":"org-alpha","apps":[{"app_name":"ghost"}]}` + "\n",
	})
	if _, err := VerifyExportBundle(gapPath); err == nil {
		t.Fatal("expected error for missing apps/ghost/app.json")
	}

	// Wrong version rejected.
	verPath := filepath.Join(dir, "ver.tar.gz")
	writeRawTarGz(t, verPath, map[string]string{
		"manifest.json": `{"version":"99","org_id":"org-alpha","apps":[]}` + "\n",
	})
	if _, err := VerifyExportBundle(verPath); err == nil {
		t.Fatal("expected error for unsupported version")
	}
}

func writeRawTarGz(t *testing.T, dest string, files map[string]string) {
	t.Helper()
	f, err := os.Create(dest)
	if err != nil {
		t.Fatalf("create %q: %v", dest, err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{
			Name: name, Mode: 0o600, Size: int64(len(body)), ModTime: time.Now(),
		}); err != nil {
			t.Fatalf("tar header %q: %v", name, err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatalf("tar write %q: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
}

func TestExportEndpointScopedToken(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	h := d.HandlerWithAuth("admin-token")

	_, orgSecret, err := d.MintToken("org-admin", "org-alpha", "")
	if err != nil {
		t.Fatalf("mint org token: %v", err)
	}
	_, appSecret, err := d.MintToken("deployer", "org-alpha", "micro-crm")
	if err != nil {
		t.Fatalf("mint app token: %v", err)
	}

	get := func(path, secret string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Org-scoped token exports its own org (empty org → still 200,
	// bundle with zero apps).
	if rec := get("/v1/export?org_id=org-alpha", orgSecret); rec.Code != http.StatusOK {
		t.Fatalf("own-org export: expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	// Foreign org denied.
	if rec := get("/v1/export?org_id=org-beta", orgSecret); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign-org export: expected 403, got %d", rec.Code)
	}
	// App-scoped token cannot export (org-level data).
	if rec := get("/v1/export?org_id=org-alpha", appSecret); rec.Code != http.StatusForbidden {
		t.Fatalf("app-scoped export: expected 403, got %d", rec.Code)
	}
	// Admin token reaches any org.
	if rec := get("/v1/export?org_id=org-beta", "admin-token"); rec.Code != http.StatusOK {
		t.Fatalf("admin export: expected 200, got %d", rec.Code)
	}
	// Missing org_id → 400.
	if rec := get("/v1/export", "admin-token"); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing org_id: expected 400, got %d", rec.Code)
	}
	// Invalid slug → 400.
	if rec := get("/v1/export?org_id=BAD!", "admin-token"); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid org_id: expected 400, got %d", rec.Code)
	}
}

// TestExportUploadToControlPlane covers the hosted path (ADR-015): a
// relayed /v1/export carrying X-Smallcloud-Export-Upload must stream the
// bundle to the CP's upload endpoint with the daemon's tunnel credential
// and return a small JSON receipt — not the bundle itself.
func TestExportUploadToControlPlane(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	cfg := sampleConfig()
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	var gotAuth, gotToken string
	var gotBody []byte
	cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/tunnel/export-upload" {
			t.Errorf("unexpected upload path %q", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		gotToken = r.Header.Get("X-Export-Token")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"stored":true,"bytes":42}`))
	}))
	defer cpSrv.Close()

	d.cloudLink = &CloudLink{CPURL: cpSrv.URL, DaemonID: "daemon_x", Secret: "sec"}

	h := d.HandlerWithAuth("admin-token")
	req := httptest.NewRequest(http.MethodGet, "/v1/export?org_id=org-alpha", nil)
	req.Header.Set("Authorization", "Bearer admin-token")
	req.Header.Set("X-Smallcloud-Export-Upload", "exp_tok_1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("export upload: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"uploaded":true`) {
		t.Fatalf("expected upload receipt, got %s", rec.Body.String())
	}
	if gotAuth != "Bearer daemon_x:sec" {
		t.Fatalf("upload auth = %q", gotAuth)
	}
	if gotToken != "exp_tok_1" {
		t.Fatalf("upload token = %q", gotToken)
	}
	// The pushed body must be a real gzip bundle, not a receipt.
	if len(gotBody) < 2 || gotBody[0] != 0x1f || gotBody[1] != 0x8b {
		t.Fatalf("uploaded body is not gzip (%d bytes)", len(gotBody))
	}
	if _, err := VerifyExportBundle(writeTempBundle(t, gotBody)); err != nil {
		t.Fatalf("uploaded bundle does not verify: %v", err)
	}
}

func writeTempBundle(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "export.tar.gz")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Without a cloud link the upload header must fail loudly — silently
// falling back to the in-band bundle would overflow the tunnel cap.
func TestExportUploadRequiresCloudLink(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	cfg := sampleConfig()
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	h := d.HandlerWithAuth("admin-token")
	req := httptest.NewRequest(http.MethodGet, "/v1/export?org_id=org-alpha", nil)
	req.Header.Set("Authorization", "Bearer admin-token")
	req.Header.Set("X-Smallcloud-Export-Upload", "exp_tok_1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("unlinked upload: expected 502, got %d (%s)", rec.Code, rec.Body.String())
	}
}
