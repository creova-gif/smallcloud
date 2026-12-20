package cp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// replicaFixture builds a CP with one account, one org, and registers
// two daemons (primary + edge candidate). Returns the pieces tests
// need; callers mark edge_reads via pollCaps.
func replicaFixture(t *testing.T) (*Store, http.Handler, Org, Registration, Registration) {
	t.Helper()
	return replicaFixturePrimary(t, true)
}

// replicaFixturePrimary builds the fixture; fakePrimary runs a goroutine
// that answers the primary's tunnel tasks (deploy-spec relays) so
// assignments polls don't stall on the 20s relay timeout. Tests that
// need to inspect the raw task pass false and drive Poll/Resolve itself.
func replicaFixturePrimary(t *testing.T, fakePrimary bool) (*Store, http.Handler, Org, Registration, Registration) {
	t.Helper()
	store := NewStore(t.TempDir() + "/state.json")
	s := NewServer(store)
	s.SetHostedEnabled(true) // fixture uses hosted orgs for multi-daemon
	h := s.Handler()

	rec := post(t, h, "/v1/accounts", map[string]string{"email": "dev@x.io"})
	var acctOut struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&acctOut)

	// Hosted org → worker daemons, so both can coexist (BYO re-register
	// evicts the previous daemon for the same org).
	rec = postAuth(t, h, "/v1/orgs", map[string]string{"name": "acme", "compute": "hosted"}, acctOut.Token)
	var org Org
	_ = json.NewDecoder(rec.Body).Decode(&org)

	regDaemon := func(label string) Registration {
		rec := postAuth(t, h, "/v1/links", map[string]string{"org_id": org.ID}, acctOut.Token)
		var link Link
		_ = json.NewDecoder(rec.Body).Decode(&link)
		rec = post(t, h, "/v1/daemons/register", map[string]string{"code": link.Code, "label": label})
		var reg Registration
		_ = json.NewDecoder(rec.Body).Decode(&reg)
		if reg.Secret == "" {
			t.Fatalf("register %s: %d %s", label, rec.Code, rec.Body)
		}
		store.NoteSeen(reg.Daemon.ID)
		return reg
	}
	primary := regDaemon("primary")
	edge := regDaemon("edge")
	if fakePrimary {
		stop := make(chan struct{})
		t.Cleanup(func() { close(stop) })
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if task := store.Poll(primary.Daemon.ID, 50*time.Millisecond); task != nil {
					store.Resolve(primary.Daemon.ID, TunnelResult{ID: task.ID, Status: http.StatusOK,
						Body: []byte(`{"deploy_spec":{"org_id":"acme","app_name":"web","fake":true}}`)})
				}
			}
		}()
	}
	return store, h, org, primary, edge
}

func daemonAuthReq(t *testing.T, h http.Handler, method, path, daemonID, secret string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	req.Header.Set("Authorization", "Bearer "+daemonID+":"+secret)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func pollCaps(t *testing.T, h http.Handler, daemonID, secret string) {
	t.Helper()
	rec := daemonAuthReq(t, h, http.MethodGet,
		"/v1/daemons/replica-assignments?caps=edge_reads", daemonID, secret, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("caps poll: %d %s", rec.Code, rec.Body)
	}
}

func postWants(t *testing.T, h http.Handler, daemonID, secret string, wants []ReplicaWant, replicas []replicaStatusReport) {
	t.Helper()
	rec := daemonAuthReq(t, h, http.MethodPost, "/v1/daemons/replica-wants",
		daemonID, secret, map[string]any{"wants": wants, "replicas": replicas})
	if rec.Code != http.StatusOK {
		t.Fatalf("wants: %d %s", rec.Code, rec.Body)
	}
}

func getAssignments(t *testing.T, h http.Handler, daemonID, secret string) []ReplicaAssignment {
	t.Helper()
	rec := daemonAuthReq(t, h, http.MethodGet,
		"/v1/daemons/replica-assignments?caps=edge_reads", daemonID, secret, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("assignments: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Assignments []ReplicaAssignment `json:"assignments"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&out)
	return out.Assignments
}

func wantFixture(orgName string) ReplicaWant {
	return ReplicaWant{
		OrgID: orgName, App: "web", Repo: "acme/web",
		SHA: "abc1234", ReplicaURL: "s3://bucket/acme/web",
		ReadReplica: true, Managed: true,
	}
}

func TestReplicaAutoAssign(t *testing.T) {
	store, h, org, primary, edge := replicaFixture(t)

	// No edge_reads capability yet → want reported but no assignment.
	postWants(t, h, primary.Daemon.ID, primary.Secret, []ReplicaWant{wantFixture(org.Name)}, nil)
	if got := getAssignments(t, h, edge.Daemon.ID, edge.Secret); len(got) != 0 {
		t.Fatalf("assigned without caps: %+v", got)
	}

	// Edge daemon asserts capability → next wants report assigns it.
	pollCaps(t, h, edge.Daemon.ID, edge.Secret)
	postWants(t, h, primary.Daemon.ID, primary.Secret, []ReplicaWant{wantFixture(org.Name)}, nil)
	got := getAssignments(t, h, edge.Daemon.ID, edge.Secret)
	if len(got) != 1 {
		t.Fatalf("want 1 assignment, got %+v", got)
	}
	a := got[0]
	if a.ReplicaDaemon != edge.Daemon.ID || a.PrimaryDaemon != primary.Daemon.ID {
		t.Fatalf("placement: %+v", a)
	}
	if a.OrgID != org.Name || a.App != "web" || a.SHA != "abc1234" {
		t.Fatalf("assignment fields: %+v", a)
	}
	if a.State != "pending" {
		t.Fatalf("state: %s", a.State)
	}
	_ = store
}

func TestReplicaAssignGates(t *testing.T) {
	_, h, org, primary, edge := replicaFixture(t)
	pollCaps(t, h, edge.Daemon.ID, edge.Secret)

	cases := map[string]ReplicaWant{
		"byo replica url":  func() ReplicaWant { w := wantFixture(org.Name); w.Managed = false; return w }(),
		"no gitops source": func() ReplicaWant { w := wantFixture(org.Name); w.Repo = ""; w.SHA = ""; return w }(),
		"not a want":       func() ReplicaWant { w := wantFixture(org.Name); w.ReadReplica = false; return w }(),
		"unknown org": func() ReplicaWant {
			w := wantFixture("ghost-org")
			return w
		}(),
	}
	for name, w := range cases {
		postWants(t, h, primary.Daemon.ID, primary.Secret, []ReplicaWant{w}, nil)
		if got := getAssignments(t, h, edge.Daemon.ID, edge.Secret); len(got) != 0 {
			t.Fatalf("%s: unexpected assignment %+v", name, got)
		}
	}
}

func TestReplicaWithdrawOnWantRemoval(t *testing.T) {
	_, h, org, primary, edge := replicaFixture(t)
	pollCaps(t, h, edge.Daemon.ID, edge.Secret)
	postWants(t, h, primary.Daemon.ID, primary.Secret, []ReplicaWant{wantFixture(org.Name)}, nil)
	if got := getAssignments(t, h, edge.Daemon.ID, edge.Secret); len(got) != 1 {
		t.Fatalf("setup: %d assignments", len(got))
	}
	// Primary reports an empty snapshot (app deleted / flag off) →
	// assignment reconciles away so the edge tears the shadow down.
	postWants(t, h, primary.Daemon.ID, primary.Secret, nil, nil)
	if got := getAssignments(t, h, edge.Daemon.ID, edge.Secret); len(got) != 0 {
		t.Fatalf("stale assignment survived: %+v", got)
	}
}

func TestReplicaStatusReport(t *testing.T) {
	_, h, org, primary, edge := replicaFixture(t)
	pollCaps(t, h, edge.Daemon.ID, edge.Secret)
	postWants(t, h, primary.Daemon.ID, primary.Secret, []ReplicaWant{wantFixture(org.Name)}, nil)

	// Shadow daemon reports health on the wants channel.
	postWants(t, h, edge.Daemon.ID, edge.Secret, nil,
		[]replicaStatusReport{{Org: org.Name, App: "web", State: "serving", LagSeconds: 1.5}})

	got := getAssignments(t, h, edge.Daemon.ID, edge.Secret)
	if len(got) != 1 || got[0].State != "serving" || got[0].LagSeconds != 1.5 {
		t.Fatalf("status not applied: %+v", got)
	}

	// A different daemon can't write status for an assignment it
	// doesn't own — the primary re-reports its want (full-snapshot
	// semantics) plus a spoofed status.
	postWants(t, h, primary.Daemon.ID, primary.Secret, []ReplicaWant{wantFixture(org.Name)},
		[]replicaStatusReport{{Org: org.Name, App: "web", State: "error"}})
	got = getAssignments(t, h, edge.Daemon.ID, edge.Secret)
	if got[0].State != "serving" {
		t.Fatalf("foreign status write: %+v", got[0])
	}
}

func TestReplicaDeploySpecRelay(t *testing.T) {
	store, h, org, primary, edge := replicaFixturePrimary(t, false)
	pollCaps(t, h, edge.Daemon.ID, edge.Secret)
	postWants(t, h, primary.Daemon.ID, primary.Secret, []ReplicaWant{wantFixture(org.Name)}, nil)

	// The assignments poll triggers a deploy-spec relay to the primary.
	// Simulate the primary daemon answering the tunnel task.
	type result struct {
		rec *httptest.ResponseRecorder
	}
	done := make(chan result, 1)
	go func() {
		rec := daemonAuthReq(t, h, http.MethodGet,
			"/v1/daemons/replica-assignments?caps=edge_reads", edge.Daemon.ID, edge.Secret, nil)
		done <- result{rec}
	}()

	var task *TunnelTask
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if tk := store.Poll(primary.Daemon.ID, 50*time.Millisecond); tk != nil {
			task = tk
			break
		}
	}
	if task == nil {
		t.Fatal("no deploy-spec task reached primary")
	}
	if task.Method != http.MethodGet || task.Path != "/v1/internal/deploy-spec?app_name=web&org_id="+org.Name {
		t.Fatalf("unexpected task: %s %s", task.Method, task.Path)
	}
	if task.Headers["Authorization"] != "Bearer "+primary.Daemon.RelaySecret {
		t.Fatal("deploy-spec task missing relay auth")
	}
	store.Resolve(primary.Daemon.ID, TunnelResult{ID: task.ID, Status: http.StatusOK,
		Body: []byte(`{"deploy_spec":{"org_id":"` + org.Name + `","app_name":"web","env":{"K":"v"}}}`)})

	res := <-done
	if res.rec.Code != http.StatusOK {
		t.Fatalf("assignments: %d %s", res.rec.Code, res.rec.Body)
	}
	var out struct {
		Assignments []struct {
			ReplicaAssignment
			DeploySpec json.RawMessage `json:"deploy_spec"`
		} `json:"assignments"`
	}
	_ = json.NewDecoder(res.rec.Body).Decode(&out)
	if len(out.Assignments) != 1 {
		t.Fatalf("assignments: %+v", out.Assignments)
	}
	if len(out.Assignments[0].DeploySpec) == 0 {
		t.Fatal("deploy_spec not relayed")
	}
	var spec map[string]any
	_ = json.Unmarshal(out.Assignments[0].DeploySpec, &spec)
	if spec["app_name"] != "web" {
		t.Fatalf("spec: %v", spec)
	}

	// Second poll hits the spec cache — no new tunnel task.
	got := getAssignments(t, h, edge.Daemon.ID, edge.Secret)
	_ = got
	if tk := store.Poll(primary.Daemon.ID, 100*time.Millisecond); tk != nil {
		t.Fatalf("cached spec refetched: %s %s", tk.Method, tk.Path)
	}
}

func TestReplicaSpecCacheExpiry(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	spec := json.RawMessage(`{"app_name":"web"}`)
	store.StoreReplicaSpec("acme", "web", "sha1", spec)
	if got, ok := store.ReplicaSpecCache("acme", "web", "sha1"); !ok || string(got) != string(spec) {
		t.Fatal("cache miss on fresh entry")
	}
	// SHA change invalidates.
	if _, ok := store.ReplicaSpecCache("acme", "web", "sha2"); ok {
		t.Fatal("stale SHA served")
	}
	// Force expiry.
	store.mu.Lock()
	c := store.replicaSpecs["acme/web"]
	c.FetchedAt = c.FetchedAt.Add(-replicaSpecCacheTTL - time.Minute)
	store.replicaSpecs["acme/web"] = c
	store.mu.Unlock()
	if _, ok := store.ReplicaSpecCache("acme", "web", "sha1"); ok {
		t.Fatal("expired spec served")
	}
}
