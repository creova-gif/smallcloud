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
	store, h, org, primary, edge, _ := replicaFixtureToken(t, true)
	return store, h, org, primary, edge
}

// replicaFixturePrimary builds the fixture; fakePrimary runs a goroutine
// that answers the primary's tunnel tasks (deploy-spec relays) so
// assignments polls don't stall on the 20s relay timeout. Tests that
// need to inspect the raw task pass false and drive Poll/Resolve itself.
// The account token is returned for account-authed calls (promote).
func replicaFixtureToken(t *testing.T, fakePrimary bool) (*Store, http.Handler, Org, Registration, Registration, string) {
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
		// Serve deploy-spec relays for BOTH daemons — post-failover the
		// promoted node becomes primary and the old primary shadows it,
		// so spec fetches can target either side (ADR-016).
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, reg := range []Registration{primary, edge} {
					if task := store.Poll(reg.Daemon.ID, 10*time.Millisecond); task != nil {
						store.Resolve(reg.Daemon.ID, TunnelResult{ID: task.ID, Status: http.StatusOK,
							Body: []byte(`{"deploy_spec":{"org_id":"acme","app_name":"web","fake":true}}`)})
					}
				}
			}
		}()
	}
	return store, h, org, primary, edge, acctOut.Token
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
	postReport(t, h, daemonID, secret, wants, replicas, nil)
}

// postReport posts the full wants-channel body including demotion acks.
func postReport(t *testing.T, h http.Handler, daemonID, secret string, wants []ReplicaWant, replicas []replicaStatusReport, demoted []replicaDemotionAck) {
	t.Helper()
	rec := daemonAuthReq(t, h, http.MethodPost, "/v1/daemons/replica-wants",
		daemonID, secret, map[string]any{"wants": wants, "replicas": replicas, "demoted": demoted})
	if rec.Code != http.StatusOK {
		t.Fatalf("wants: %d %s", rec.Code, rec.Body)
	}
}

func getAssignments(t *testing.T, h http.Handler, daemonID, secret string) []ReplicaAssignment {
	t.Helper()
	assigns, _ := pollAssignments(t, h, daemonID, secret, "edge_reads")
	return assigns
}

// pollAssignments hits the assignments endpoint with an explicit caps
// string and returns both rows — demotions ride every poll (ADR-016).
func pollAssignments(t *testing.T, h http.Handler, daemonID, secret, caps string) ([]ReplicaAssignment, []ReplicaDemotion) {
	t.Helper()
	path := "/v1/daemons/replica-assignments"
	if caps != "" {
		path += "?caps=" + caps
	}
	rec := daemonAuthReq(t, h, http.MethodGet, path, daemonID, secret, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("assignments: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Assignments []ReplicaAssignment `json:"assignments"`
		Demotions   []ReplicaDemotion   `json:"demotions"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&out)
	return out.Assignments, out.Demotions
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
	store, h, org, primary, edge, _ := replicaFixtureToken(t, false)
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

// TestReplicaPromoteFenceCycle exercises the full ADR-016 lifecycle:
// promote gate → fence → want-confirm → demotion directive → ack →
// receipt → fresh auto-assign for the promoted node.
func TestReplicaPromoteFenceCycle(t *testing.T) {
	store, h, org, primary, edge, acctToken := replicaFixtureToken(t, true)
	pollCaps(t, h, edge.Daemon.ID, edge.Secret)
	// The old primary is also edge-capable — after failover it becomes
	// the natural next replica (failback-as-shadow).
	pollCaps(t, h, primary.Daemon.ID, primary.Secret)
	postWants(t, h, primary.Daemon.ID, primary.Secret, []ReplicaWant{wantFixture(org.Name)}, nil)
	if got := getAssignments(t, h, edge.Daemon.ID, edge.Secret); len(got) != 1 {
		t.Fatalf("setup: want 1 assignment, got %+v", got)
	}

	// Fresh heartbeat → non-drill promote refused.
	rec := postAuth(t, h, "/v1/apps/"+org.Name+"/web/promote", map[string]any{}, acctToken)
	if rec.Code != http.StatusConflict {
		t.Fatalf("healthy promote: %d %s", rec.Code, rec.Body)
	}

	// Stale the primary heartbeat → promote issues the fence.
	store.mu.Lock()
	d := store.Daemons[primary.Daemon.ID]
	d.LastSeenAt = time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	store.Daemons[primary.Daemon.ID] = d
	store.mu.Unlock()
	rec = postAuth(t, h, "/v1/apps/"+org.Name+"/web/promote", map[string]any{}, acctToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("promote: %d %s", rec.Code, rec.Body)
	}
	var promoteOut struct {
		State      string            `json:"status"`
		FenceToken string            `json:"fence_token"`
		Assignment ReplicaAssignment `json:"assignment"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&promoteOut)
	fence := promoteOut.FenceToken
	if fence == "" || promoteOut.State != "fenced" {
		t.Fatalf("promote response: %+v", promoteOut)
	}

	// Retried promote is idempotent — same token, no re-fence.
	rec = postAuth(t, h, "/v1/apps/"+org.Name+"/web/promote", map[string]any{}, acctToken)
	var again struct {
		FenceToken string `json:"fence_token"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&again)
	if again.FenceToken != fence {
		t.Fatalf("re-promote minted new fence: %q vs %q", again.FenceToken, fence)
	}

	// Edge sees the fenced row on its assignments poll.
	got := getAssignments(t, h, edge.Daemon.ID, edge.Secret)
	if len(got) != 1 || got[0].State != "fenced" || got[0].FenceToken != fence ||
		got[0].PrevPrimaryDaemon != primary.Daemon.ID {
		t.Fatalf("fenced assignment: %+v", got)
	}

	// Edge want WITHOUT the fence token does not confirm — and a
	// shadow "serving" status report in the same window must not
	// corrupt the fenced state either (the fence lifecycle owns
	// state until demotion ack, ADR-016).
	edgeWant := wantFixture(org.Name)
	postWants(t, h, edge.Daemon.ID, edge.Secret, []ReplicaWant{edgeWant},
		[]replicaStatusReport{{Org: org.Name, App: "web", State: "serving"}})
	got = getAssignments(t, h, edge.Daemon.ID, edge.Secret)
	if got[0].State != "fenced" {
		t.Fatalf("unfenced want/status corrupted fence: %+v", got[0])
	}

	// Edge want carrying the fence token confirms → promoted. The
	// promoted node keeps advertising the want (with the token) on
	// every report — that standing want is what auto-assign uses for
	// the next replica placement after the cycle closes.
	edgeWant.FenceToken = fence
	postWants(t, h, edge.Daemon.ID, edge.Secret, []ReplicaWant{edgeWant}, nil)
	got = getAssignments(t, h, edge.Daemon.ID, edge.Secret)
	if got[0].State != "promoted" || got[0].PromotedAt == 0 {
		t.Fatalf("want-confirm failed: %+v", got[0])
	}

	// The fenced primary gets its demotion directive on a caps-less
	// poll — no edge_reads capability required (ADR-016).
	_, demotions := pollAssignments(t, h, primary.Daemon.ID, primary.Secret, "")
	if len(demotions) != 1 || demotions[0].Org != org.Name || demotions[0].App != "web" ||
		demotions[0].FenceToken != fence {
		t.Fatalf("demotions: %+v", demotions)
	}
	// And NOT on the edge daemon's poll — it's not the prev primary.
	if _, dm := pollAssignments(t, h, edge.Daemon.ID, edge.Secret, "edge_reads"); len(dm) != 0 {
		t.Fatalf("edge got foreign demotion: %+v", dm)
	}

	// Primary acks the demotion → receipt emitted, row deleted, and
	// the promoted node's want drives a fresh assignment (to the
	// freshly-online old primary as the new shadow).
	postReport(t, h, primary.Daemon.ID, primary.Secret, nil, nil,
		[]replicaDemotionAck{{Org: org.Name, App: "web"}})
	// The closing row is gone everywhere — the promoted node's want
	// drove a fresh assignment with roles swapped: edge is now
	// primary, the freshly-online old primary is the new shadow.
	if got := getAssignments(t, h, edge.Daemon.ID, edge.Secret); len(got) != 0 {
		t.Fatalf("closing row survived ack on edge: %+v", got)
	}
	got = getAssignments(t, h, primary.Daemon.ID, primary.Secret)
	if len(got) != 1 || got[0].FenceToken != "" || got[0].State == "fenced" {
		t.Fatalf("post-failover placement: %+v", got)
	}
	if got[0].PrimaryDaemon != edge.Daemon.ID || got[0].ReplicaDaemon != primary.Daemon.ID {
		t.Fatalf("post-failover roles not swapped: %+v", got[0])
	}

	// Failover receipt is queryable and carries the fence + window.
	rec = getAuth(t, h, "/v1/apps/"+org.Name+"/web/failover", acctToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("failover: %d %s", rec.Code, rec.Body)
	}
	var receipts struct {
		Receipts []FailoverReceipt `json:"receipts"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&receipts)
	if len(receipts.Receipts) != 1 {
		t.Fatalf("receipts: %+v", receipts.Receipts)
	}
	r := receipts.Receipts[0]
	if r.FenceToken != fence || r.PromotedDaemon != edge.Daemon.ID ||
		r.PrimaryDaemon != primary.Daemon.ID || r.Drill ||
		r.SplitBrainWindowMs < 0 || r.PromotedAt == 0 || r.DemotedAt == 0 {
		t.Fatalf("receipt: %+v", r)
	}
}

// TestReplicaPromoteDrillBypassesHeartbeat covers the drill path: a
// healthy primary can be fenced for rehearsal.
func TestReplicaPromoteDrillBypassesHeartbeat(t *testing.T) {
	_, h, org, primary, edge, acctToken := replicaFixtureToken(t, true)
	pollCaps(t, h, edge.Daemon.ID, edge.Secret)
	postWants(t, h, primary.Daemon.ID, primary.Secret, []ReplicaWant{wantFixture(org.Name)}, nil)
	if got := getAssignments(t, h, edge.Daemon.ID, edge.Secret); len(got) != 1 {
		t.Fatalf("setup: %d assignments", len(got))
	}
	rec := postAuth(t, h, "/v1/apps/"+org.Name+"/web/promote",
		map[string]any{"drill": true}, acctToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("drill promote: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Assignment ReplicaAssignment `json:"assignment"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&out)
	if !out.Assignment.Drill || out.Assignment.FenceToken == "" {
		t.Fatalf("drill assignment: %+v", out.Assignment)
	}
}

// TestReplicaPromoteAckBeforeConfirm covers the drill-realistic
// ordering: the tunnel demote lands in milliseconds, so the previous
// primary's demotion ack usually arrives BEFORE the edge's next
// assignments poll promotes the shadow. The fence row must survive
// the early ack — deleting it would strand the app with no writer —
// and the shadow's continued "serving" status reports must not
// corrupt the fenced state the promotion confirm matches on.
func TestReplicaPromoteAckBeforeConfirm(t *testing.T) {
	_, h, org, primary, edge, acctToken := replicaFixtureToken(t, true)
	pollCaps(t, h, edge.Daemon.ID, edge.Secret)
	// The old primary is edge-capable too — it becomes the new
	// shadow once the promoted node's want drives re-placement.
	pollCaps(t, h, primary.Daemon.ID, primary.Secret)
	postWants(t, h, primary.Daemon.ID, primary.Secret, []ReplicaWant{wantFixture(org.Name)}, nil)
	if got := getAssignments(t, h, edge.Daemon.ID, edge.Secret); len(got) != 1 {
		t.Fatalf("setup: want 1 assignment, got %+v", got)
	}

	rec := postAuth(t, h, "/v1/apps/"+org.Name+"/web/promote",
		map[string]any{"drill": true}, acctToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("promote: %d %s", rec.Code, rec.Body)
	}
	var promoteOut struct {
		FenceToken string `json:"fence_token"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&promoteOut)
	fence := promoteOut.FenceToken

	// Primary acks the demotion while the row is still fenced —
	// the row must NOT close: the edge has not confirmed promotion.
	postReport(t, h, primary.Daemon.ID, primary.Secret, nil, nil,
		[]replicaDemotionAck{{Org: org.Name, App: "web"}})
	got := getAssignments(t, h, edge.Daemon.ID, edge.Secret)
	if len(got) != 1 || got[0].State != "fenced" || got[0].FenceToken != fence {
		t.Fatalf("early ack deleted fence row: %+v", got)
	}
	if rec := getAuth(t, h, "/v1/apps/"+org.Name+"/web/failover", acctToken); rec.Code != http.StatusOK {
		t.Fatalf("failover mid-cycle: %d", rec.Code)
	} else {
		var receipts struct {
			Receipts []FailoverReceipt `json:"receipts"`
		}
		_ = json.NewDecoder(rec.Body).Decode(&receipts)
		if len(receipts.Receipts) != 0 {
			t.Fatalf("receipt before promotion confirm: %+v", receipts.Receipts)
		}
	}

	// The shadow's health reports keep flowing while it waits for
	// its poll — they must not flip fenced→serving (which would
	// break the want-confirm match).
	edgeWant := wantFixture(org.Name)
	postWants(t, h, edge.Daemon.ID, edge.Secret, nil,
		[]replicaStatusReport{{Org: org.Name, App: "web", State: "serving"}})
	got = getAssignments(t, h, edge.Daemon.ID, edge.Secret)
	if got[0].State != "fenced" {
		t.Fatalf("status report corrupted fenced state: %+v", got[0])
	}

	// Edge confirms → second half of the cycle → receipt + row gone.
	edgeWant.FenceToken = fence
	postWants(t, h, edge.Daemon.ID, edge.Secret, []ReplicaWant{edgeWant}, nil)
	if got := getAssignments(t, h, edge.Daemon.ID, edge.Secret); len(got) != 0 {
		t.Fatalf("confirmed row survived close: %+v", got)
	}
	rec = getAuth(t, h, "/v1/apps/"+org.Name+"/web/failover", acctToken)
	var receipts struct {
		Receipts []FailoverReceipt `json:"receipts"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&receipts)
	if len(receipts.Receipts) != 1 {
		t.Fatalf("receipts: %+v", receipts.Receipts)
	}
	r := receipts.Receipts[0]
	if r.FenceToken != fence || r.PromotedAt == 0 || r.DemotedAt == 0 ||
		r.SplitBrainWindowMs < 0 {
		t.Fatalf("receipt missing timestamps: %+v", r)
	}

	// The promoted node's standing want (still carrying the fence
	// token) drives a fresh assignment — roles swapped.
	got = getAssignments(t, h, primary.Daemon.ID, primary.Secret)
	if len(got) != 1 || got[0].PrimaryDaemon != edge.Daemon.ID ||
		got[0].ReplicaDaemon != primary.Daemon.ID {
		t.Fatalf("post-failover placement: %+v", got)
	}
}

// TestReplicaPromoteNoAssignment covers the 404 gate.
func TestReplicaPromoteNoAssignment(t *testing.T) {
	_, h, org, _, _, acctToken := replicaFixtureToken(t, true)
	rec := postAuth(t, h, "/v1/apps/"+org.Name+"/web/promote",
		map[string]any{"drill": true}, acctToken)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("promote without assignment: %d %s", rec.Code, rec.Body)
	}
}

// pollSteers decodes the steers list riding every assignments poll
// (ADR-017) — demoted nodes re-learn the promoted writer's proxy
// target from it after the fence row closes.
func pollSteers(t *testing.T, h http.Handler, daemonID, secret string) []ReplicaSteer {
	t.Helper()
	rec := daemonAuthReq(t, h, http.MethodGet,
		"/v1/daemons/replica-assignments", daemonID, secret, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("steers poll: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Steers []ReplicaSteer `json:"steers"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&out)
	return out.Steers
}

// TestReplicaSteerPropagation covers ADR-017 end to end at the CP:
// the shadow advertises steer_addr on its pre-fence status report →
// the fenced assignment carries it → the demotion directive delivers
// it to the old primary → after the cycle closes the promoted node's
// standing want keeps publishing it on the steers poll.
func TestReplicaSteerPropagation(t *testing.T) {
	_, h, org, primary, edge, acctToken := replicaFixtureToken(t, true)
	pollCaps(t, h, edge.Daemon.ID, edge.Secret)
	pollCaps(t, h, primary.Daemon.ID, primary.Secret)
	postWants(t, h, primary.Daemon.ID, primary.Secret, []ReplicaWant{wantFixture(org.Name)}, nil)
	if got := getAssignments(t, h, edge.Daemon.ID, edge.Secret); len(got) != 1 {
		t.Fatalf("setup: want 1 assignment, got %+v", got)
	}

	// Shadow reports steer_addr while still RO — the assignment
	// learns where traffic should go before any fence exists.
	postWants(t, h, edge.Daemon.ID, edge.Secret, nil,
		[]replicaStatusReport{{
			Org: org.Name, App: "web", State: "serving",
			LagSeconds: 2.5, SteerAddr: "http://127.0.0.1:19000",
		}})

	rec := postAuth(t, h, "/v1/apps/"+org.Name+"/web/promote",
		map[string]any{"drill": true}, acctToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("promote: %d %s", rec.Code, rec.Body)
	}
	var promoteOut struct {
		FenceToken string            `json:"fence_token"`
		Assignment ReplicaAssignment `json:"assignment"`
	}
	_ = json.NewDecoder(rec.Body).Decode(&promoteOut)
	fence := promoteOut.FenceToken
	if promoteOut.Assignment.SteerAddr != "http://127.0.0.1:19000" {
		t.Fatalf("fenced assignment lost steer addr: %+v", promoteOut.Assignment)
	}

	// The demotion directive carries the steer target to the old
	// primary — poll-carried, no capability required.
	_, demotions := pollAssignments(t, h, primary.Daemon.ID, primary.Secret, "")
	if len(demotions) != 1 || demotions[0].SteerAddr != "http://127.0.0.1:19000" {
		t.Fatalf("demotion steer addr: %+v", demotions)
	}

	// Edge confirms promotion; its standing want now advertises the
	// promoted writer's own steer addr (may differ from the shadow's
	// pre-fence one if the port moved).
	edgeWant := wantFixture(org.Name)
	edgeWant.FenceToken = fence
	edgeWant.SteerAddr = "http://127.0.0.1:19001"
	postWants(t, h, edge.Daemon.ID, edge.Secret, []ReplicaWant{edgeWant}, nil)

	// Once the promoted want advertises its addr, a poll-carried
	// demotion prefers it over the shadow's stale RO upstream —
	// the RO container is halted at promotion, so 19000 is dead.
	_, demotions = pollAssignments(t, h, primary.Daemon.ID, primary.Secret, "")
	if len(demotions) != 1 || demotions[0].SteerAddr != "http://127.0.0.1:19001" {
		t.Fatalf("post-confirm demotion steer: %+v", demotions)
	}

	postReport(t, h, primary.Daemon.ID, primary.Secret, nil, nil,
		[]replicaDemotionAck{{Org: org.Name, App: "web"}})

	// Fence row closed → assignment gone, but the steers poll still
	// publishes the promoted writer for the demoted node.
	if got := getAssignments(t, h, edge.Daemon.ID, edge.Secret); len(got) != 0 {
		t.Fatalf("closing row survived: %+v", got)
	}
	steers := pollSteers(t, h, primary.Daemon.ID, primary.Secret)
	found := false
	for _, s := range steers {
		if s.Org == org.Name && s.App == "web" {
			found = true
			if s.SteerAddr != "http://127.0.0.1:19001" {
				t.Fatalf("steer addr: %+v", s)
			}
		}
	}
	if !found {
		t.Fatalf("promoted steer missing from poll: %+v", steers)
	}
}
