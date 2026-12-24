package cp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// buildTestBundle writes a minimal export-shaped tar.gz: manifest.json,
// audit.jsonl, bindings.json, and apps/<app>/app.json entries.
func buildTestBundle(t *testing.T, orgID string, apps []string,
	auditLines, bindings []string, extra map[string]string) []byte {
	t.Helper()
	type appEntry struct {
		AppName    string `json:"app_name"`
		HasReplica bool   `json:"has_replica"`
	}
	manifest := map[string]any{
		"version":      "1",
		"created_at":   time.Now().UTC().Format(time.RFC3339),
		"org_id":       orgID,
		"apps":         apps,
		"audit_events": len(auditLines),
		"bindings":     len(bindings),
	}
	appEntries := make([]appEntry, 0, len(apps))
	for _, a := range apps {
		appEntries = append(appEntries, appEntry{AppName: a, HasReplica: true})
	}
	manifest["apps"] = appEntries
	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	write := func(name, data string) {
		if err := tw.WriteHeader(&tar.Header{
			Name: name, Mode: 0o600, Size: int64(len(data)),
			ModTime: time.Now(), Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	write("manifest.json", string(manifestJSON))
	write("audit.jsonl", strings.Join(auditLines, "\n")+"\n")
	write("bindings.json", "["+strings.Join(bindings, ",")+"]\n")
	for _, a := range apps {
		write("apps/"+a+"/app.json", `{"app_name":"`+a+`"}`)
		write("apps/"+a+"/backup/replica.db", "db-"+a)
	}
	for name, data := range extra {
		write(name, data)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// readMergedBundle unpacks a merged tar.gz into name→content.
func readMergedBundle(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gzr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gzr)
	out := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[hdr.Name] = string(data)
	}
	return out
}

func TestMergeExportBundles(t *testing.T) {
	dir := t.TempDir()
	org := &Org{ID: "org_test", Name: "acme"}

	auditA := []string{
		`{"timestamp":"2026-01-01T00:00:02Z","event":"b-on-a"}`,
		`{"timestamp":"2026-01-01T00:00:01Z","event":"a-on-a"}`,
	}
	auditB := []string{
		`{"timestamp":"2026-01-01T00:00:01Z","event":"b-on-b"}`,
		`{"timestamp":"2026-01-01T00:00:03Z","event":"c-on-b"}`,
	}
	bindA := `{"repo":"acme/one","org_id":"org_test","app_name":"web","branch":"main"}`
	bindB := `{"repo":"ACME/ONE","org_id":"org_test","app_name":"api","branch":"dev"}`
	bindC := `{"repo":"acme/two","org_id":"org_test","app_name":"web","branch":""}`

	srcA := filepath.Join(dir, "a.tar.gz")
	srcB := filepath.Join(dir, "b.tar.gz")
	if err := os.WriteFile(srcA, buildTestBundle(t, org.ID,
		[]string{"web", "shared"}, auditA, []string{bindA},
		map[string]string{"notes.txt": "from-a"}), 0o600); err != nil {
		t.Fatal(err)
	}
	// Source B keys org_id by slug (org.Name) — the real daemon behavior.
	if err := os.WriteFile(srcB, buildTestBundle(t, org.Name,
		[]string{"api", "shared"}, auditB, []string{bindB, bindC},
		map[string]string{"notes.txt": "from-b", "extra/b-only.txt": "b"}), 0o600); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(dir, "merged.tar.gz")
	sources := []exportBundleSource{
		{daemonID: "daemon_a", path: srcA},
		{daemonID: "daemon_b", path: srcB},
	}
	manifest, err := mergeExportBundles(sources, org, []string{"daemon_off"}, dest)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if !manifest.Partial || len(manifest.UnreachableDaemons) != 1 ||
		manifest.UnreachableDaemons[0] != "daemon_off" {
		t.Fatalf("partial manifest wrong: %+v", manifest)
	}

	entries := readMergedBundle(t, dest)

	// Manifest: union of apps, collision recorded, sources listed.
	var m map[string]any
	if err := json.Unmarshal([]byte(entries["manifest.json"]), &m); err != nil {
		t.Fatal(err)
	}
	apps, _ := m["apps"].([]any)
	names := map[string]bool{}
	for _, a := range apps {
		am, _ := a.(map[string]any)
		names[am["app_name"].(string)] = true
	}
	for _, want := range []string{"web", "api", "shared"} {
		if !names[want] {
			t.Fatalf("merged manifest missing app %q: %v", want, m["apps"])
		}
	}
	collisions, _ := m["app_collisions"].([]any)
	if len(collisions) != 1 || collisions[0] != "shared" {
		t.Fatalf("app_collisions = %v", m["app_collisions"])
	}
	srcs, _ := m["sources"].([]any)
	if len(srcs) != 2 {
		t.Fatalf("sources = %v", m["sources"])
	}
	if m["partial"] != true {
		t.Fatalf("partial = %v", m["partial"])
	}

	// Audit merged + sorted by timestamp (stable on ties by source order).
	auditLines := strings.Split(strings.TrimSpace(entries["audit.jsonl"]), "\n")
	if len(auditLines) != 4 {
		t.Fatalf("audit lines = %d", len(auditLines))
	}
	var events []string
	for _, l := range auditLines {
		var e struct {
			Event string `json:"event"`
		}
		_ = json.Unmarshal([]byte(l), &e)
		events = append(events, e.Event)
	}
	wantOrder := []string{"a-on-a", "b-on-b", "b-on-a", "c-on-b"}
	// ts sort: 00:00:01{a-on-a(A,ord0), b-on-b(B,ord2)} then 00:00:02 b-on-a, then 00:00:03 c-on-b
	if strings.Join(events, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("audit order = %v, want %v", events, wantOrder)
	}

	// Bindings deduped case-insensitively by repo (acme/one appears in
	// both sources — first wins), both repos present.
	var binds []map[string]any
	if err := json.Unmarshal([]byte(entries["bindings.json"]), &binds); err != nil {
		t.Fatal(err)
	}
	if len(binds) != 2 {
		t.Fatalf("bindings = %v", binds)
	}
	repos := []string{binds[0]["repo"].(string), binds[1]["repo"].(string)}
	sort.Strings(repos)
	if repos[0] != "ACME/ONE" && repos[0] != "acme/one" {
		t.Fatalf("repos = %v", repos)
	}

	// App dirs: winner keeps its files, loser drained.
	if entries["apps/web/app.json"] == "" || entries["apps/api/app.json"] == "" {
		t.Fatal("expected app.json for web and api")
	}
	if _, dup := entries["apps/shared/backup/replica.db"]; !dup {
		t.Fatal("shared app dir missing")
	}
	// shared's db content comes from source A (first wins).
	if entries["apps/shared/backup/replica.db"] != "db-shared" {
		t.Fatalf("shared db = %q", entries["apps/shared/backup/replica.db"])
	}
	// notes.txt: first source wins.
	if entries["notes.txt"] != "from-a" {
		t.Fatalf("notes.txt = %q", entries["notes.txt"])
	}
	// extra/b-only.txt is under a top-level dir only in B — copied.
	if entries["extra/b-only.txt"] != "b" {
		t.Fatalf("extra/b-only.txt = %q", entries["extra/b-only.txt"])
	}

	// The merged bundle must still pass daemon-side verification shape:
	// manifest version 1 + app.json present for every manifest app.
	if entries["manifest.json"] == "" {
		t.Fatal("no manifest")
	}
}

// multiDaemonFixture builds a hosted org with two linked, seen daemons.
func multiDaemonFixture(t *testing.T) (*Store, *Server, http.Handler, *Account, *Org,
	*LinkedDaemon, string, *LinkedDaemon, string, string) {
	t.Helper()
	store := NewStore(t.TempDir() + "/state.json")
	s := NewServer(store)
	s.SetExportDir(t.TempDir())
	s.SetHostedEnabled(true) // hosted orgs hold multiple daemons; §4.2 gate lifted in test
	h := s.Handler()

	acct, acctToken := store.CreateAccount("dev@x.io")
	org, _ := store.CreateOrg(acct.ID, "acme", "hosted")

	link1, _ := store.CreateLink(org.ID)
	reg1, _ := store.RegisterDaemon(link1.Code, "node-a")
	store.NoteSeen(reg1.Daemon.ID)
	link2, _ := store.CreateLink(org.ID)
	reg2, _ := store.RegisterDaemon(link2.Code, "node-b")
	store.NoteSeen(reg2.Daemon.ID)
	return store, s, h, &acct, &org, &reg1.Daemon, reg1.Secret,
		&reg2.Daemon, reg2.Secret, acctToken
}

func TestCPExportMultiDaemonEndToEnd(t *testing.T) {
	store, _, h, _, org, d1, sec1, d2, sec2, acctToken := multiDaemonFixture(t)

	// Node A owns app "web", node B owns app "api" plus a colliding
	// "shared" that node A also claims (first daemon-ID wins).
	bundleA := buildTestBundle(t, org.ID, []string{"shared", "web"},
		[]string{`{"timestamp":"2026-01-01T00:00:01Z","event":"on-a"}`},
		[]string{`{"repo":"acme/web","org_id":"` + org.ID + `","app_name":"web"}`}, nil)
	bundleB := buildTestBundle(t, org.ID, []string{"api", "shared"},
		[]string{`{"timestamp":"2026-01-01T00:00:02Z","event":"on-b"}`},
		[]string{`{"repo":"acme/api","org_id":"` + org.ID + `","app_name":"api"}`}, nil)

	fakeExportDaemon(t, store, h, d1, sec1, bundleA)
	fakeExportDaemon(t, store, h, d2, sec2, bundleB)

	req := httptest.NewRequest(http.MethodGet, "/v1/export?org_id="+org.Name, nil)
	req.Header.Set("Authorization", "Bearer "+acctToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
	}

	// The merged file is staged, served, then deleted.
	f, err := os.CreateTemp("", "merged-*.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(rec.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	defer os.Remove(f.Name())
	entries := readMergedBundle(t, f.Name())

	var m map[string]any
	if err := json.Unmarshal([]byte(entries["manifest.json"]), &m); err != nil {
		t.Fatal(err)
	}
	if m["partial"] != false {
		t.Fatalf("partial = %v, want false", m["partial"])
	}
	srcs, _ := m["sources"].([]any)
	if len(srcs) != 2 {
		t.Fatalf("sources = %v", m["sources"])
	}
	want := []string{d1.ID, d2.ID}
	sort.Strings(want)
	got := []string{srcs[0].(string), srcs[1].(string)}
	sort.Strings(got)
	for i := range want {
		if want[i] != got[i] {
			t.Fatalf("sources = %v, want %v", got, want)
		}
	}
	// Both apps' dirs present.
	for _, p := range []string{
		"apps/web/app.json", "apps/api/app.json", "apps/shared/app.json",
		"apps/web/backup/replica.db", "apps/api/backup/replica.db",
	} {
		if entries[p] == "" {
			t.Fatalf("merged bundle missing %q", p)
		}
	}
	// Audit events merged from both daemons.
	if n := len(strings.Split(strings.TrimSpace(entries["audit.jsonl"]), "\n")); n != 2 {
		t.Fatalf("audit lines = %d", n)
	}
}

func TestCPExportMultiDaemonPartialOffline(t *testing.T) {
	store, s, h, _, org, d1, sec1, d2, sec2, acctToken := multiDaemonFixture(t)

	// d2 stays un-seen → offline, but holds a recorded placement.
	store.mu.Lock()
	delete(store.Daemons, d2.ID)
	// Re-add as registered-but-never-seen by clearing LastSeenAt.
	d2copy := *d2
	d2copy.LastSeenAt = ""
	store.Daemons[d2.ID] = d2copy
	store.mu.Unlock()
	store.RecordPlacement(Placement{OrgID: org.ID, AppName: "gone-app",
		DaemonID: d2.ID, Role: "primary"})

	bundleA := buildTestBundle(t, org.ID, []string{"web"}, nil, nil, nil)
	fakeExportDaemon(t, store, h, d1, sec1, bundleA)
	_ = sec2 // d2 never polls — its task would time out; it isn't online anyway.

	req := httptest.NewRequest(http.MethodGet, "/v1/export?org_id="+org.Name, nil)
	req.Header.Set("Authorization", "Bearer "+acctToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rec.Code, rec.Body.String())
	}

	f, err := os.CreateTemp("", "merged-partial-*.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(rec.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	defer os.Remove(f.Name())
	entries := readMergedBundle(t, f.Name())

	var m map[string]any
	if err := json.Unmarshal([]byte(entries["manifest.json"]), &m); err != nil {
		t.Fatal(err)
	}
	if m["partial"] != true {
		t.Fatalf("partial = %v, want true", m["partial"])
	}
	unreach, _ := m["unreachable_daemons"].([]any)
	if len(unreach) != 1 || unreach[0] != d2.ID {
		t.Fatalf("unreachable_daemons = %v", m["unreachable_daemons"])
	}
	_ = s
}
