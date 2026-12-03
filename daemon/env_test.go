package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Managed secrets: PUT merges keys, DELETE unsets, POST reveal returns
// values (audited), GET stays names-only.
func TestAppEnvWriteAndReveal(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(dir, 1<<20)
	d.SetRuntime(&stubContainerRuntime{upstream: "127.0.0.1:18099"})

	cfg := sampleConfig()
	cfg.Env = map[string]string{"EXISTING": "keep-me"}
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	h := d.HandlerWithAuth("")
	do := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, rdr)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// PUT merge.
	rec := do("PUT", "/v1/apps/org-alpha/micro-crm/env",
		map[string]any{"env": map[string]string{"API_KEY": "s3cr3t", "EXISTING": "updated"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("env PUT: %d %s", rec.Code, rec.Body.String())
	}
	var putOut struct {
		EnvKeys []string `json:"env_keys"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &putOut)
	if strings.Join(putOut.EnvKeys, ",") != "API_KEY,EXISTING" {
		t.Fatalf("unexpected env_keys: %v", putOut.EnvKeys)
	}

	// Container restarted with new env (stub records specs).
	rt := d.Runtime().(*stubContainerRuntime)
	last := rt.started[len(rt.started)-1]
	if last.Env["API_KEY"] != "s3cr3t" || last.Env["EXISTING"] != "updated" {
		t.Fatalf("container env not updated: %v", last.Env)
	}

	// GET stays names-only.
	rec = do("GET", "/v1/apps/org-alpha/micro-crm/env", nil)
	if strings.Contains(rec.Body.String(), "s3cr3t") {
		t.Fatal("GET env leaked a value")
	}

	// Reveal returns values + audits env_revealed (names only).
	rec = do("POST", "/v1/apps/org-alpha/micro-crm/env/reveal", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "s3cr3t") {
		t.Fatalf("reveal: %d %s", rec.Code, rec.Body.String())
	}
	var revealOut struct {
		Env map[string]string `json:"env"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &revealOut)
	if revealOut.Env["API_KEY"] != "s3cr3t" {
		t.Fatalf("reveal env: %v", revealOut.Env)
	}
	audited := false
	for _, ev := range d.Audit().Snapshot() {
		if ev.Type == "env_revealed" && strings.Contains(ev.Detail, "API_KEY") &&
			!strings.Contains(ev.Detail, "s3cr3t") {
			audited = true
		}
	}
	if !audited {
		t.Fatal("expected env_revealed audit with key names only")
	}

	// DELETE unset.
	rec = do("DELETE", "/v1/apps/org-alpha/micro-crm/env",
		map[string]any{"unset": []string{"API_KEY", "MISSING"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("env DELETE: %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &putOut)
	if strings.Join(putOut.EnvKeys, ",") != "EXISTING" {
		t.Fatalf("unexpected env_keys after unset: %v", putOut.EnvKeys)
	}

	// Values persist across restart (sealed at rest if key set — here plaintext).
	d2 := NewDaemon(t.TempDir(), t.TempDir())
	statePath := dir + "/state.json"
	if err := d.SaveState(statePath); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := d2.LoadState(statePath); err != nil {
		t.Fatalf("load: %v", err)
	}
	rec = do("POST", "/v1/apps/org-alpha/micro-crm/env/reveal", nil)
	// d2 has no route running but meta loaded — reveal via d2's handler.
	h2 := d2.HandlerWithAuth("")
	req := httptest.NewRequest("POST", "/v1/apps/org-alpha/micro-crm/env/reveal", nil)
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req)
	if !strings.Contains(rec2.Body.String(), `"EXISTING":"updated"`) ||
		strings.Contains(rec2.Body.String(), "API_KEY") {
		t.Fatalf("env not persisted correctly: %s", rec2.Body.String())
	}
}

// Redeploy with empty source_ref reuses the app's staged source.
func TestRedeployReusesStagedSource(t *testing.T) {
	dir := t.TempDir()
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(dir, 1<<20)
	rt := &stubContainerRuntime{upstream: "127.0.0.1:18098"}
	d.SetRuntime(rt)

	store := d.Sources()
	bundle := tarBytes(t, map[string]string{"Dockerfile": "FROM scratch\n"})
	ref, wantDir, err := store.StageUpload("org-alpha", "micro-crm", "", bytes.NewReader(bundle))
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	cfg := sampleConfig()
	if _, err := d.DeployWithSource(cfg, "v1", ref); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	started := len(rt.started)
	// Redeploy with no source_ref — must rebuild from the stored ref, not ".".
	if _, err := d.DeployWithSource(cfg, "v2", ""); err != nil {
		t.Fatalf("redeploy: %v", err)
	}
	if len(rt.started) <= started {
		t.Fatal("redeploy did not start a container")
	}
	if got := rt.started[len(rt.started)-1].AppDir; got != wantDir {
		t.Fatalf("redeploy used wrong source dir: got %q want %q", got, wantDir)
	}
}

func TestAppEnvRejectsUnsafeKeys(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	cfg := sampleConfig()
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	h := d.HandlerWithAuth("")
	for _, key := range []string{"LD_PRELOAD", "LD_LIBRARY_PATH", "BAD=KEY", "HAS SPACE"} {
		body, _ := json.Marshal(map[string]any{"env": map[string]string{key: "x"}})
		req := httptest.NewRequest("PUT", "/v1/apps/org-alpha/micro-crm/env", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("unsafe key %q accepted: %d %s", key, rec.Code, rec.Body.String())
		}
	}
	// NUL byte in value rejected.
	body, _ := json.Marshal(map[string]any{"env": map[string]string{"OK_KEY": "a\x00b"}})
	req := httptest.NewRequest("PUT", "/v1/apps/org-alpha/micro-crm/env", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("NUL value accepted: %d", rec.Code)
	}
}

func TestSaveStateSealsReleaseSnapshotEnv(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetRuntime(&stubContainerRuntime{upstream: "127.0.0.1:18001"})
	d.SetStateKey("test-passphrase")

	cfg := sampleConfig()
	cfg.Env = map[string]string{"API_KEY": "s3cr3t-release-env"}
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("deploy v1: %v", err)
	}
	// Second deploy snapshots v1's spec — including its Env — into
	// meta.Releases. That copy must be sealed at rest too.
	if _, err := d.Deploy(cfg, "v2"); err != nil {
		t.Fatalf("deploy v2: %v", err)
	}

	path := filepath.Join(t.TempDir(), "state.json")
	if err := d.SaveState(path); err != nil {
		t.Fatalf("save: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if strings.Contains(string(raw), "s3cr3t-release-env") {
		t.Fatal("release snapshot env persisted in plaintext")
	}

	// Reload: live meta env and the release snapshot env both unseal.
	d2 := NewDaemon(t.TempDir(), t.TempDir())
	d2.SetStateKey("test-passphrase")
	if err := d2.LoadState(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	d2.metaMu.RLock()
	m := d2.appMeta[tenantKey("org-alpha", "micro-crm")]
	spec, hasSpec := m.Releases["v1"]
	d2.metaMu.RUnlock()
	if m.Env["API_KEY"] != "s3cr3t-release-env" {
		t.Fatalf("live env not restored: %+v", m.Env)
	}
	if !hasSpec || spec.Env["API_KEY"] != "s3cr3t-release-env" {
		t.Fatalf("release snapshot env not restored: %+v", spec.Env)
	}
}
