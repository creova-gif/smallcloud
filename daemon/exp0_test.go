package daemon

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tarBytes builds an in-memory tar. Entries ending in "/" become directories;
// entries starting with "!" become symlinks (name after "!" is the linkname).
func tarBytes(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	for _, name := range names {
		body := entries[name]
		var hdr *tar.Header
		switch {
		case strings.HasPrefix(name, "!"):
			hdr = &tar.Header{Name: strings.TrimPrefix(name, "!"), Typeflag: tar.TypeSymlink, Linkname: body, Mode: 0o777}
		case strings.HasSuffix(name, "/"):
			hdr = &tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755}
		default:
			hdr = &tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(body)), Mode: 0o644}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %q: %v", name, err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(body)); err != nil {
				t.Fatalf("write tar body %q: %v", name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}
	return buf.Bytes()
}

func TestSourceStoreStagePromotesTree(t *testing.T) {
	store := NewSourceStore(t.TempDir(), 1<<20)
	bundle := tarBytes(t, map[string]string{
		"app/":        "",
		"app/main.go": "package main\n",
		"app/run.sh":  "#!/bin/sh\n",
	})

	ref, dir, err := store.StageUpload("acme", "web", "", bytes.NewReader(bundle))
	if err != nil {
		t.Fatalf("StageUpload failed: %v", err)
	}
	if !strings.HasPrefix(ref, "sha256:") {
		t.Fatalf("expected sha256: ref, got %q", ref)
	}
	for _, rel := range []string{"app/main.go", "app/run.sh"} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			t.Fatalf("expected promoted file %s: %v", rel, err)
		}
	}
	if entries, _ := filepath.Glob(filepath.Join(store.root, "acme", "web", ".staging-*")); len(entries) > 0 {
		t.Fatalf("staging dir left behind: %v", entries)
	}
}

func TestSourceStoreRejectsTraversalAndSymlinks(t *testing.T) {
	store := NewSourceStore(t.TempDir(), 1<<20)
	cases := map[string]map[string]string{
		"dotdot":   {"../escape.txt": "x"},
		"absolute": {"/etc/passwd": "x"},
		"nested":   {"ok/../../escape.txt": "x"},
		"symlink":  {"!link.sh": "/bin/sh"},
		"hardlink": {},
	}
	for name, entries := range cases {
		if name == "hardlink" {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			_ = tw.WriteHeader(&tar.Header{Name: "hl", Typeflag: tar.TypeLink, Linkname: "target"})
			_ = tw.Close()
			if _, _, err := store.StageUpload("acme", name, "", &buf); !errors.Is(err, ErrSourceInvalid) {
				t.Fatalf("hardlink: expected ErrSourceInvalid, got %v", err)
			}
			continue
		}
		_, _, err := store.StageUpload("acme", name, "", bytes.NewReader(tarBytes(t, entries)))
		if !errors.Is(err, ErrSourceInvalid) {
			t.Fatalf("%s: expected ErrSourceInvalid, got %v", name, err)
		}
		if _, statErr := os.Stat(filepath.Join(store.root, "..", "escape.txt")); statErr == nil {
			t.Fatalf("%s: file escaped the stage dir", name)
		}
	}
}

func TestSourceStoreOversizeAndHashMismatch(t *testing.T) {
	store := NewSourceStore(t.TempDir(), 64)
	big := tarBytes(t, map[string]string{"big.bin": strings.Repeat("x", 1024)})
	if _, _, err := store.StageUpload("acme", "web", "", bytes.NewReader(big)); !errors.Is(err, ErrSourceTooLarge) {
		t.Fatalf("expected ErrSourceTooLarge, got %v", err)
	}

	bigStore := NewSourceStore(t.TempDir(), 1<<20)
	small := tarBytes(t, map[string]string{"f.txt": "hello"})
	if _, _, err := bigStore.StageUpload("acme", "web", "deadbeef", bytes.NewReader(small)); !errors.Is(err, ErrSourceInvalid) {
		t.Fatalf("expected sha mismatch ErrSourceInvalid, got %v", err)
	}
}

func TestSourceStoreDedupAndGC(t *testing.T) {
	store := NewSourceStore(t.TempDir(), 1<<20)
	bundle := tarBytes(t, map[string]string{"f.txt": "v1"})
	ref1, dir1, err := store.StageUpload("acme", "web", "", bytes.NewReader(bundle))
	if err != nil {
		t.Fatalf("first upload: %v", err)
	}
	ref2, dir2, err := store.StageUpload("acme", "web", "", bytes.NewReader(bundle))
	if err != nil {
		t.Fatalf("second upload: %v", err)
	}
	if ref1 != ref2 || dir1 != dir2 {
		t.Fatalf("identical uploads should dedup: %s/%s vs %s/%s", ref1, dir1, ref2, dir2)
	}

	// GC retains the live ref plus sourceKeepGenerations newest trees; it
	// needs > keepGenerations+1 trees before it reaps anything.
	base := time.Now().Add(-time.Hour)
	var dirs []string
	var refs []string
	for i := 0; i < sourceKeepGenerations+3; i++ {
		b := tarBytes(t, map[string]string{"f.txt": fmt.Sprintf("v%d", i)})
		r, dd, err := store.StageUpload("acme", "web", "", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("upload %d: %v", i, err)
		}
		mtime := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(dd, mtime, mtime); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
		dirs = append(dirs, dd)
		refs = append(refs, r)
	}
	if err := store.GC("acme", "web", refs[0]); err != nil {
		t.Fatalf("GC: %v", err)
	}
	if _, err := os.Stat(dirs[0]); err != nil {
		t.Fatalf("GC removed the live ref %s: %v", refs[0], err)
	}
	if _, err := os.Stat(dirs[1]); err == nil {
		t.Fatalf("GC kept dead ref %s", refs[1])
	}
	newest := dirs[len(dirs)-1]
	if _, err := os.Stat(newest); err != nil {
		t.Fatalf("GC removed the newest ref: %v", err)
	}
}

func TestRenderRouteTableMultipleApps(t *testing.T) {
	table := RenderRouteTable([]RouteEntry{
		{OrgID: "b", AppName: "web", Domain: "b.example", ActiveUpstream: "127.0.0.1:9002"},
		{OrgID: "a", AppName: "web", Domain: "a.example", ActiveUpstream: "127.0.0.1:9001"},
	}, map[string]string{})
	if !strings.Contains(table, "a.example {") || !strings.Contains(table, "b.example {") {
		t.Fatalf("expected both domains in table:\n%s", table)
	}
	if strings.Index(table, "a.example") > strings.Index(table, "b.example") {
		t.Fatalf("expected deterministic domain sort:\n%s", table)
	}
}

func TestCaddyRouterTwoAppsCoexist(t *testing.T) {
	applier := &stubApplier{}
	router := NewCaddyRouterWithApplier(applier)

	if _, err := router.SwapRoute("acme", "web", "web.acme.example", "v1", "127.0.0.1:9001"); err != nil {
		t.Fatalf("first swap: %v", err)
	}
	if _, err := router.SwapRoute("acme", "api", "api.acme.example", "v1", "127.0.0.1:9002"); err != nil {
		t.Fatalf("second swap: %v", err)
	}
	if !strings.Contains(applier.lastCfg, "web.acme.example") || !strings.Contains(applier.lastCfg, "api.acme.example") {
		t.Fatalf("second deploy wiped the first app's route:\n%s", applier.lastCfg)
	}
}

func TestCaddyRouterFailedApplyRestoresRoute(t *testing.T) {
	applier := &stubApplier{}
	router := NewCaddyRouterWithApplier(applier)

	if _, err := router.SwapRoute("acme", "web", "web.acme.example", "v1", "127.0.0.1:9001"); err != nil {
		t.Fatalf("first swap: %v", err)
	}
	applier.err = errors.New("caddy rejected config")
	if _, err := router.SwapRoute("acme", "api", "api.acme.example", "v1", "127.0.0.1:9002"); err == nil {
		t.Fatal("expected swap failure")
	}
	if _, ok := router.GetRoute("acme", "api"); ok {
		t.Fatal("failed swap left a route committed")
	}
	if _, ok := router.GetRoute("acme", "web"); !ok {
		t.Fatal("failed swap destroyed the existing route")
	}

	// Same rollback path for an existing app's failed re-swap.
	if _, err := router.SwapRoute("acme", "web", "web.acme.example", "v2", "127.0.0.1:9010"); err == nil {
		t.Fatal("expected re-swap failure")
	}
	applier.err = nil
	got, _ := router.GetRoute("acme", "web")
	if got.ActiveReleaseID != "v1" {
		t.Fatalf("expected v1 restored after failed swap, got %+v", got)
	}
}

func TestDeleteRouteReappliesTable(t *testing.T) {
	applier := &stubApplier{}
	router := NewCaddyRouterWithApplier(applier)
	_, _ = router.SwapRoute("acme", "web", "web.acme.example", "v1", "127.0.0.1:9001")
	_, _ = router.SwapRoute("acme", "api", "api.acme.example", "v1", "127.0.0.1:9002")

	router.DeleteRoute("acme", "web")
	if strings.Contains(applier.lastCfg, "web.acme.example") {
		t.Fatalf("deleted route still in applied table:\n%s", applier.lastCfg)
	}
	if !strings.Contains(applier.lastCfg, "api.acme.example") {
		t.Fatalf("surviving route missing after delete:\n%s", applier.lastCfg)
	}
}

func TestLastGoodSnapshotWritten(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(dir, 0)
	applier := &stubApplier{}
	d.router.SetApplier(applier)

	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	snap, err := os.ReadFile(filepath.Join(dir, "route-table.last-good.caddyfile"))
	if err != nil {
		t.Fatalf("last-good snapshot not written: %v", err)
	}
	if !strings.Contains(string(snap), "crm.smallcloud.dev") {
		t.Fatalf("snapshot missing deployed domain:\n%s", snap)
	}
}

func TestDeployDomainCollisionRejected(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	other := sampleConfig()
	other.App.Name = "impostor"
	if _, err := d.Deploy(other, "v1"); err == nil || !strings.Contains(err.Error(), "already claimed") {
		t.Fatalf("expected domain collision error, got %v", err)
	}
	// Same app redeploying its own domain is not a collision.
	if _, err := d.Deploy(sampleConfig(), "v2"); err != nil {
		t.Fatalf("redeploy of same app failed: %v", err)
	}
}

func TestDeployWithSourceRefBuildsFromStore(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(dir, 1<<20)
	rt := &stubContainerRuntime{upstream: "127.0.0.1:18001"}
	d.SetRuntime(rt)

	store := d.Sources()
	bundle := tarBytes(t, map[string]string{"Dockerfile": "FROM scratch\n"})
	ref, wantDir, err := store.StageUpload("org-alpha", "micro-crm", "", bytes.NewReader(bundle))
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err := d.DeployWithSource(sampleConfig(), "v1", ref); err != nil {
		t.Fatalf("deploy with source_ref: %v", err)
	}
	if got := rt.started[len(rt.started)-1].AppDir; got != wantDir {
		t.Fatalf("expected AppDir %q, got %q", wantDir, got)
	}

	if _, err := d.DeployWithSource(sampleConfig(), "v2", "sha256:nonexistent"); err == nil {
		t.Fatal("expected error for unknown source_ref")
	}
}

func TestDeployPersistsState(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(dir, 0)
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("state.json not persisted after deploy: %v", err)
	}
	if !strings.Contains(string(raw), "micro-crm") || !strings.Contains(string(raw), "crm.smallcloud.dev") {
		t.Fatalf("state.json missing appMeta:\n%s", raw)
	}
}

func TestReconcileContainersRestartsDead(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	rt := &stubContainerRuntime{upstream: "127.0.0.1:18001"}
	d.SetRuntime(rt)
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	starts := len(rt.started)
	rt.dead = true
	d.ReconcileContainers(context.Background())
	if len(rt.started) <= starts {
		t.Fatal("reconcile did not restart the dead container")
	}
	restarted := rt.started[len(rt.started)-1]
	if restarted.ReleaseID != "v1" || restarted.Port != 18001 {
		t.Fatalf("restart spec wrong: %+v", restarted)
	}
}

func TestAllocatePortAvoidsBoundAndRouted(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	ln, err := net.Listen("tcp", "127.0.0.1:18001")
	if err != nil {
		t.Skipf("port 18001 unavailable: %v", err)
	}
	defer ln.Close()

	// Route an app onto 18002 so the allocator must skip both bound and routed.
	if _, err := d.router.SwapRoute("acme", "web", "web.acme.example", "v1", "127.0.0.1:18002"); err != nil {
		t.Fatalf("swap: %v", err)
	}
	got := d.allocatePort(1)
	if got == 18001 || got == 18002 {
		t.Fatalf("allocated colliding port %d", got)
	}
	if portBound(got) {
		t.Fatalf("allocated a bound port %d", got)
	}
}

func TestUploadSourceHandler(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	h := d.Handler()

	bundle := tarBytes(t, map[string]string{"Dockerfile": "FROM scratch\n"})
	req := httptest.NewRequest("PUT", "/v1/apps/acme/web/source", bytes.NewReader(bundle))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "sha256:") {
		t.Fatalf("expected source_ref in response: %s", rec.Body.String())
	}
}

func TestChunkedSourceUpload(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 4<<20)
	h := d.Handler()

	bundle := tarBytes(t, map[string]string{
		"Dockerfile": "FROM scratch\n",
		"app.py":     "print('hi')\n",
	})
	mid := len(bundle) / 2
	putChunk := func(uploadID string, idx int, b []byte) int {
		req := httptest.NewRequest("PUT",
			fmt.Sprintf("/v1/apps/acme/web/source/chunks/%s?index=%d", uploadID, idx),
			bytes.NewReader(b))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	// Chunks may arrive out of order.
	if c := putChunk("upl_abcdefghij", 1, bundle[mid:]); c != 204 {
		t.Fatalf("chunk 1: %d", c)
	}
	if c := putChunk("upl_abcdefghij", 0, bundle[:mid]); c != 204 {
		t.Fatalf("chunk 0: %d", c)
	}

	// Wrong declared sha must fail and drop the session.
	sum := sha256.Sum256(bundle)
	req := httptest.NewRequest("POST",
		"/v1/apps/acme/web/source/chunks/upl_abcdefghij/complete?sha256="+hex.EncodeToString(sum[:]), nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "sha256:") {
		t.Fatalf("complete: %d %s", rec.Code, rec.Body.String())
	}

	// Second session: bad sha256 → SOURCE_INVALID, session removed.
	if c := putChunk("upl_second1234", 0, bundle); c != 204 {
		t.Fatalf("chunk: %d", c)
	}
	req = httptest.NewRequest("POST",
		"/v1/apps/acme/web/source/chunks/upl_second1234/complete?sha256="+strings.Repeat("0", 64), nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("bad sha complete: %d %s", rec.Code, rec.Body.String())
	}
	// Completing again must 404 — the failed session was cleaned up.
	req = httptest.NewRequest("POST",
		"/v1/apps/acme/web/source/chunks/upl_second1234/complete", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Fatalf("re-complete: %d", rec.Code)
	}
}

func TestUnhaltRestartsDeadContainer(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	rt := &stubContainerRuntime{upstream: "127.0.0.1:18001"}
	d.SetRuntime(rt)
	cfg := sampleConfig()
	cfg.Budget.MaxMonthlyUSD = 1.00
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	// Trip the breaker (RecordSpend reports the breach as an error — expected),
	// kill the container, then top up to unhalt.
	_, _ = d.RecordSpend("org-alpha", "micro-crm", 2.00)
	route, _ := d.router.GetRoute("org-alpha", "micro-crm")
	if !route.Halted {
		t.Fatal("expected halted route after spend breach")
	}
	rt.dead = true
	starts := len(rt.started)
	if _, err := d.SetMaxBudget("org-alpha", "micro-crm", 100.00); err != nil {
		t.Fatalf("raise budget: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(rt.started) <= starts && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(rt.started) <= starts {
		t.Fatal("unhalt did not restart the dead container")
	}
}

func TestIdempotentDeploySameRelease(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	rt := &stubContainerRuntime{upstream: "127.0.0.1:18001"}
	d.SetRuntime(rt)

	first, err := d.Deploy(sampleConfig(), "v1")
	if err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	starts := len(rt.started)

	second, err := d.Deploy(sampleConfig(), "v1")
	if err != nil {
		t.Fatalf("idempotent redeploy should succeed, got %v", err)
	}
	if !second.Idempotent {
		t.Fatal("expected Idempotent=true on duplicate release_id")
	}
	if len(rt.started) != starts {
		t.Fatalf("idempotent redeploy started a new container: %d -> %d", starts, len(rt.started))
	}
	if second.Upstream != first.Upstream {
		t.Fatalf("idempotent result upstream changed: %s vs %s", first.Upstream, second.Upstream)
	}
}

func TestReleaseExistsConflictOnDifferentInputs(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	rt := &stubContainerRuntime{upstream: "127.0.0.1:18001"}
	d.SetRuntime(rt)

	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	other := sampleConfig()
	other.App.Domain = "other.smallcloud.dev"
	if _, err := d.Deploy(other, "v1"); !errors.Is(err, ErrReleaseExists) {
		t.Fatalf("expected ErrReleaseExists for reused id with different inputs, got %v", err)
	}
}

func TestSourceStoreFailedUploadLeavesNoNamespace(t *testing.T) {
	store := NewSourceStore(t.TempDir(), 1<<20)
	bad := tarBytes(t, map[string]string{"../escape.txt": "x"})
	for i := 0; i < 3; i++ {
		app := fmt.Sprintf("bad-%d", i)
		if _, _, err := store.StageUpload("acme", app, "", bytes.NewReader(bad)); !errors.Is(err, ErrSourceInvalid) {
			t.Fatalf("expected ErrSourceInvalid, got %v", err)
		}
		if _, err := os.Stat(filepath.Join(store.root, "acme", app)); !os.IsNotExist(err) {
			t.Fatalf("failed upload left namespace %s behind", app)
		}
	}
	if n := store.namespaceCount(); n != 0 {
		t.Fatalf("failed uploads counted as namespaces: %d", n)
	}
	// A good upload to the same app name still works afterwards.
	bundle := tarBytes(t, map[string]string{"app/main.go": "package main\n"})
	if _, _, err := store.StageUpload("acme", "bad-0", "", bytes.NewReader(bundle)); err != nil {
		t.Fatalf("re-upload after failure: %v", err)
	}
}

func TestIdempotentDeployDetectsEnvAndStorageChanges(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetRuntime(&stubContainerRuntime{upstream: "127.0.0.1:18001"})

	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("first deploy: %v", err)
	}
	// Identical redeploy stays idempotent.
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("identical redeploy: %v", err)
	}
	// Rotated env must not silently no-op as idempotent.
	rotated := sampleConfig()
	rotated.Env = map[string]string{"API_KEY": "new-secret"}
	if _, err := d.Deploy(rotated, "v1"); !errors.Is(err, ErrReleaseExists) {
		t.Fatalf("env change: got %v, want ErrReleaseExists", err)
	}
	// Changed storage replica path likewise.
	moved := sampleConfig()
	moved.Storage.ReplicaURL = "s3://other-bucket/path"
	if _, err := d.Deploy(moved, "v1"); !errors.Is(err, ErrReleaseExists) {
		t.Fatalf("replica change: got %v, want ErrReleaseExists", err)
	}
	// Changed sqlite path likewise.
	relocated := sampleConfig()
	relocated.Storage.SQLitePath = "/data/other.db"
	if _, err := d.Deploy(relocated, "v1"); !errors.Is(err, ErrReleaseExists) {
		t.Fatalf("sqlite path change: got %v, want ErrReleaseExists", err)
	}
}

// GitHub codeload tarballs open with a pax_global_header entry ('g').
// extractTar must skip it — real gitops fetches were rejected with
// "unsupported entry type" before this was handled.
func TestSourceStoreSkipsPaxGlobalHeader(t *testing.T) {
	store := NewSourceStore(t.TempDir(), 1<<20)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{
		Name:       "pax_global_header",
		Typeflag:   tar.TypeXGlobalHeader,
		PAXRecords: map[string]string{"comment": "from-codeload"},
	}); err != nil {
		t.Fatalf("write pax header: %v", err)
	}
	body := []byte("package main\n")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "repo-main/app/main.go",
		Typeflag: tar.TypeReg,
		Size:     int64(len(body)),
		Mode:     0o644,
	}); err != nil {
		t.Fatalf("write file header: %v", err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatalf("write file body: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}

	ref, dir, err := store.StageUpload("acme", "web", "", &buf)
	if err != nil {
		t.Fatalf("StageUpload with pax_global_header: %v", err)
	}
	if !strings.HasPrefix(ref, "sha256:") {
		t.Fatalf("expected sha256 ref, got %q", ref)
	}
	if _, err := os.Stat(filepath.Join(dir, "repo-main/app/main.go")); err != nil {
		t.Fatalf("expected extracted file: %v", err)
	}
}
