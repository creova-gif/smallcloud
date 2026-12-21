package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Edge read replicas P3a (docs/adr/014-edge-replica-shadow-deploy.md):
// CP-driven placement of read replicas on *other* daemons. A shadow
// replica is a routeless twin — same build inputs as the primary,
// RO container + restore loop, no Caddy route, no budget, no domain.
//
// Daemon side of the contract:
//   - replica wants: apps this daemon hosts with read_replicas=true
//     are reported to CP (repo binding + commit SHA + replica URL).
//   - assignments poll: CP returns {org, app, repo, sha, replica_url,
//     deploy_spec} rows; each becomes a shadow deploy via the gitops
//     fetch path (SHA-pinned, so the replica builds identical source).
//   - replica status: shadow states + lag ride the wants report so CP
//     can show per-node health.

// replicaWant is one app's replication desire as reported to CP.
type replicaWant struct {
	Org         string `json:"org"`
	App         string `json:"app"`
	ReadReplica bool   `json:"read_replicas"`
	ReplicaURL  string `json:"replica_url,omitempty"`
	Repo        string `json:"repo,omitempty"`
	SHA         string `json:"sha,omitempty"`
	Managed     bool   `json:"managed_bucket,omitempty"`
	// FenceToken is echoed only by a promoted node — CP confirms the
	// P3b fence cycle on it (ADR-016).
	FenceToken string `json:"fence_token,omitempty"`
	// SteerAddr is the address peers should proxy to for this app's
	// writer (ADR-017): set once promoted so CP can steer the demoted
	// node's domain here.
	SteerAddr string `json:"steer_addr,omitempty"`
}

// replicaDemotionAck tells CP this daemon applied a demotion
// directive — its app meta is marked Demoted and it will never
// resume writes (ADR-016).
type replicaDemotionAck struct {
	Org string `json:"org"`
	App string `json:"app"`
}

// replicaAppStatus is this daemon's live shadow-replica state for one
// assigned app, reported back on the wants channel.
type replicaAppStatus struct {
	Org        string  `json:"org"`
	App        string  `json:"app"`
	State      string  `json:"state"`
	LagSeconds float64 `json:"lag_seconds"`
	// SteerAddr advertises where traffic should go if this shadow is
	// promoted (ADR-017) — reported while still RO so CP can steer the
	// old primary's domain the moment it demotes.
	SteerAddr string `json:"steer_addr,omitempty"`
}

// repoForApp reverse-looks a repo binding for an app name.
func (d *Daemon) repoForApp(appName string) string {
	d.bindingsMu.RLock()
	defer d.bindingsMu.RUnlock()
	for repo, b := range d.bindings {
		if b.AppName == appName {
			return repo
		}
	}
	return ""
}

// replicaWantsSnapshot builds the wants + live shadow-status +
// demotion-ack payload from appMeta. Shadow entries are excluded from
// wants (a replica node doesn't re-advertise the app it shadows);
// demoted metas are excluded too — a fenced previous primary is not
// a writer and must not re-advertise the want (ADR-016).
func (d *Daemon) replicaWantsSnapshot() (wants []replicaWant, statuses []replicaAppStatus, demoted []replicaDemotionAck) {
	d.metaMu.RLock()
	metas := make([]AppMeta, 0, len(d.appMeta))
	for _, m := range d.appMeta {
		metas = append(metas, m)
	}
	d.metaMu.RUnlock()
	for _, m := range metas {
		if m.Preview != nil {
			continue
		}
		if m.Demoted {
			demoted = append(demoted, replicaDemotionAck{Org: m.OrgID, App: m.AppName})
			continue
		}
		if m.Shadow {
			st := EdgeReplicaStatus{}
			if s := d.edgeReplicas(); s != nil {
				if v := s.Status(tenantKey(m.OrgID, m.AppName)); v != nil {
					st = *v
				}
			}
			statuses = append(statuses, replicaAppStatus{
				Org: m.OrgID, App: m.AppName, State: st.State, LagSeconds: st.LagSeconds,
				SteerAddr: d.steerAddrFor(st.Upstream),
			})
			continue
		}
		if !m.ReadReplicas {
			continue
		}
		managed := m.ReplicaURL != "" && m.ReplicaURL == d.managedReplicaURL(m.OrgID, m.AppName)
		w := replicaWant{
			Org: m.OrgID, App: m.AppName, ReadReplica: true,
			ReplicaURL: m.ReplicaURL,
			Repo:       firstNonEmpty(m.Repo, d.repoForApp(m.AppName)),
			SHA:        m.CommitSHA,
			Managed:    managed,
		}
		if m.Promoted {
			w.FenceToken = m.PromoteFence
			w.SteerAddr = m.SteerAddr
		}
		wants = append(wants, w)
	}
	return wants, statuses, demoted
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// replicaReportLoop posts wants + shadow statuses to CP on tunnel
// start and every replicaReportInterval. Daemon-authed like the
// github-token pull; skipped entirely when unlinked.
func (d *Daemon) replicaReportLoop(ctx context.Context) {
	// Always post when linked: an empty snapshot is meaningful — it
	// tells CP this daemon's wants/shadows are gone, so stale
	// assignments get reconciled instead of lingering forever.
	report := func() {
		wants, statuses, demoted := d.replicaWantsSnapshot()
		d.postReplicaReport(wants, statuses, demoted)
	}
	report()
	ticker := time.NewTicker(replicaReportInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			report()
		}
	}
}

const replicaReportInterval = 2 * time.Minute

// reportReplicasNow fires one wants report off the ticker — used after
// a demotion so the ack reaches CP without waiting a full interval
// (ADR-016).
func (d *Daemon) reportReplicasNow() {
	wants, statuses, demoted := d.replicaWantsSnapshot()
	d.postReplicaReport(wants, statuses, demoted)
}

func (d *Daemon) postReplicaReport(wants []replicaWant, statuses []replicaAppStatus, demoted []replicaDemotionAck) {
	d.cloudMu.Lock()
	link := d.cloudLink
	d.cloudMu.Unlock()
	if link == nil {
		return
	}
	body, _ := json.Marshal(map[string]any{
		"wants": wants, "replicas": statuses, "demoted": demoted,
	})
	req, err := http.NewRequest(http.MethodPost, link.CPURL+"/v1/daemons/replica-wants", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+link.DaemonID+":"+link.Secret)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

// --- assignments ---------------------------------------------------------

// cpReplicaAssignment is one CP-issued placement row. State/FenceToken
// carry the P3b fence lifecycle (ADR-016): fenced/promoted rows direct
// this daemon to promote its shadow to writer.
type cpReplicaAssignment struct {
	Org        string          `json:"org"`
	App        string          `json:"app"`
	Repo       string          `json:"repo"`
	SHA        string          `json:"sha"`
	ReplicaURL string          `json:"replica_url"`
	Managed    bool            `json:"managed_bucket"`
	State      string          `json:"state"`
	FenceToken string          `json:"fence_token"`
	DeploySpec json.RawMessage `json:"deploy_spec,omitempty"`
}

// cpReplicaDemotion is the CP→daemon directive ordering this daemon
// (as fenced previous primary) to stop writes and re-restore.
// SteerAddr (ADR-017) is where the domain should proxy once demoted —
// empty means no steering info yet; the steers poll list backstops.
type cpReplicaDemotion struct {
	Org        string `json:"org"`
	App        string `json:"app"`
	FenceToken string `json:"fence_token"`
	SteerAddr  string `json:"steer_addr,omitempty"`
}

// cpSteer is a CP-published proxy target for a demoted app (ADR-017):
// the promoted writer's address, delivered on every assignments poll
// so a late or changed steer_addr still reaches this node.
type cpSteer struct {
	Org       string `json:"org"`
	App       string `json:"app"`
	SteerAddr string `json:"steer_addr"`
}

// fetchReplicaAssignmentsLoop polls CP for this daemon's assignments
// and demotion directives. Every linked daemon polls — a fenced
// primary must hear its demotion even without the edge_reads
// capability (ADR-016); assignment application stays edge-gated.
func (d *Daemon) fetchReplicaAssignmentsLoop(ctx context.Context) {
	for {
		d.syncReplicaAssignments(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(replicaAssignInterval):
		}
	}
}

const replicaAssignInterval = 30 * time.Second

func (d *Daemon) syncReplicaAssignments(ctx context.Context) {
	d.cloudMu.Lock()
	link := d.cloudLink
	d.cloudMu.Unlock()
	if link == nil {
		return
	}
	caps := ""
	if edgeReadsEnabled() {
		caps = "edge_reads"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		link.CPURL+"/v1/daemons/replica-assignments?caps="+caps, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+link.DaemonID+":"+link.Secret)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	var out struct {
		Assignments []cpReplicaAssignment `json:"assignments"`
		Demotions   []cpReplicaDemotion   `json:"demotions"`
		Steers      []cpSteer             `json:"steers"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return
	}
	// Demotion directives apply on every daemon — this is how a fenced
	// previous primary learns to stop writes (ADR-016).
	for _, dm := range out.Demotions {
		d.applyReplicaDemotion(ctx, dm)
	}
	// Steering directives apply on every daemon too — only demoted
	// metas act on them (ADR-017).
	for _, st := range out.Steers {
		d.applyReplicaSteer(st)
	}
	if !edgeReadsEnabled() {
		return
	}
	assigned := make(map[string]bool)
	for _, a := range out.Assignments {
		assigned[tenantKey(a.Org, a.App)] = true
		d.applyReplicaAssignment(ctx, a)
	}
	// A successful poll is authoritative: any local shadow not in the
	// assignment set lost its placement (want gone, app deleted, or
	// reassigned) — tear it down.
	d.metaMu.RLock()
	shadows := make([]string, 0)
	for key, m := range d.appMeta {
		if m.Shadow {
			shadows = append(shadows, key)
		}
	}
	d.metaMu.RUnlock()
	for _, key := range shadows {
		if !assigned[key] {
			d.removeShadow(key)
		}
	}
}

// applyReplicaSteer installs (or refreshes) the proxy route a demoted
// node keeps for its app's domain (ADR-017). Idempotent — the route's
// current SteerUpstream is compared first so the 30s poll doesn't
// re-audit or re-apply an unchanged steer.
func (d *Daemon) applyReplicaSteer(st cpSteer) {
	if st.Org == "" || st.App == "" || !validSteerAddr(st.SteerAddr) {
		return
	}
	key := tenantKey(st.Org, st.App)
	d.metaMu.RLock()
	meta, ok := d.appMeta[key]
	d.metaMu.RUnlock()
	if !ok {
		return
	}
	route, has := d.router.GetRoute(st.Org, st.App)
	if has && route.SteerUpstream == st.SteerAddr {
		return
	}
	// Steer applies to demoted metas, and to any meta still holding a
	// steered route after failback — a shadow that took over a demoted
	// node's proxy route keeps it fresh instead of going stale.
	if !meta.Demoted && !(has && route.SteerUpstream != "") {
		return
	}
	var err error
	if has {
		err = d.router.SteerRoute(st.Org, st.App, st.SteerAddr)
	} else {
		// The demotion deleted the route before the steer target was
		// known — recreate it from the meta's domain or the backstop
		// can never heal (observed on staging: edge_steer_failed
		// "no route registered" left the domain dark).
		err = d.router.InstallSteerRoute(st.Org, st.App, meta.Domain, st.SteerAddr)
	}
	if err != nil {
		d.audit.Record(AuditEvent{Type: "edge_steer_failed", OrgID: st.Org, AppName: st.App,
			Detail: "upstream=" + st.SteerAddr + " error=" + err.Error()})
		return
	}
	d.audit.Record(AuditEvent{Type: "edge_route_steered", OrgID: st.Org, AppName: st.App,
		Detail: "upstream=" + st.SteerAddr})
}

// removeShadow tears down a shadow replica: stops the supervisor
// entry (container + restore loop + port), drops the routeless meta,
// and persists. Staged source is left for GC like other app dirs.
func (d *Daemon) removeShadow(key string) {
	if s := d.edgeReplicas(); s != nil {
		s.Remove(key)
	}
	var orgID, appName string
	d.metaMu.Lock()
	if m, ok := d.appMeta[key]; ok && m.Shadow {
		orgID, appName = m.OrgID, m.AppName
		delete(d.appMeta, key)
	}
	d.metaMu.Unlock()
	d.audit.Record(AuditEvent{Type: "edge_shadow_removed", OrgID: orgID, AppName: appName,
		Detail: "assignment withdrawn"})
	d.persistNow()
}

// applyReplicaAssignment shadow-deploys one assignment. Idempotent:
// a live shadow with the same SHA is left alone; a newer SHA
// restage+restarts via the supervisor's generation check. Fenced or
// promoted rows (P3b, ADR-016) redirect to the promotion path.
func (d *Daemon) applyReplicaAssignment(ctx context.Context, a cpReplicaAssignment) {
	if a.Org == "" || a.App == "" {
		return
	}
	key := tenantKey(a.Org, a.App)
	d.metaMu.RLock()
	meta, exists := d.appMeta[key]
	d.metaMu.RUnlock()
	if (a.State == "fenced" || a.State == "promoted") && a.FenceToken != "" {
		d.maybePromoteShadow(ctx, a, meta, exists)
		return
	}
	if exists && meta.Shadow && meta.CommitSHA == a.SHA && meta.SourceRef != "" {
		// Idempotent only while the supervisor still holds a live
		// entry — after a daemon restart the meta survives but the
		// replica doesn't, so fall through and redeploy.
		if s := d.edgeReplicas(); s != nil && s.Status(key) != nil {
			return
		}
	}
	if len(a.DeploySpec) == 0 {
		return // CP hasn't relayed the deploy spec yet — next poll
	}
	var spec AppMeta
	if err := json.Unmarshal(a.DeploySpec, &spec); err != nil {
		d.audit.Record(AuditEvent{Type: "edge_shadow_failed", OrgID: a.Org, AppName: a.App,
			Detail: "deploy_spec decode: " + err.Error()})
		return
	}
	if a.Repo == "" || a.SHA == "" {
		d.audit.Record(AuditEvent{Type: "edge_shadow_skipped", OrgID: a.Org, AppName: a.App,
			Detail: "no gitops source (repo/sha)"})
		return
	}
	d.shadowDeploy(ctx, a, spec)
}

// shadowDeploy fetches the SHA-pinned source, stages it, and starts
// the RO replica container + restore loop. Mirrors previewFromPR's
// fetch+stage half; the deploy half is the edge-replica supervisor,
// which owns the container lifecycle.
func (d *Daemon) shadowDeploy(ctx context.Context, a cpReplicaAssignment, spec AppMeta) {
	fail := func(stage string, err error) {
		d.audit.Record(AuditEvent{Type: "edge_shadow_failed", OrgID: a.Org, AppName: a.App,
			Detail: fmt.Sprintf("%s: %v", stage, err)})
	}
	rc, err := d.sourceFetcher().FetchTarball(ctx, a.Repo, a.SHA)
	if err != nil {
		fail("fetch", err)
		return
	}
	defer rc.Close()
	sources := d.Sources()
	if sources == nil {
		fail("stage", fmt.Errorf("no state dir bound"))
		return
	}
	ref, _, err := sources.StageGitHubUpload(a.Org, a.App, "", gunzipReader(rc))
	if err != nil {
		fail("stage", err)
		return
	}
	dir, err := sources.Resolve(a.Org, a.App, ref)
	if err != nil {
		fail("resolve", err)
		return
	}

	// Rebuild the deploy-shaped config from the relayed spec — same
	// inheritance shape cfgFromAppMeta uses for push redeploys.
	cfg := cfgFromAppMeta(a.Org, a.App, "", spec)
	cfg.Env = spec.Env
	cfg.Resources.CPUMillicores = spec.CPUMillicores
	cfg.Resources.MemoryMB = spec.MemoryMB
	cfg.App.Healthcheck = spec.Healthcheck
	cfg.Storage.SQLitePath = spec.SQLitePath
	cfg.Storage.ReplicaURL = a.ReplicaURL
	cfg.Storage.SyncMs = spec.SyncMs
	if cfg.Storage.SyncMs <= 0 {
		cfg.Storage.SyncMs = 1000
	}
	cfg.Storage.ReadReplicas = true
	cfg.Storage.ReadReplicaMaxLagS = spec.ReadReplicaMaxLagS

	meta := AppMeta{
		OrgID: a.Org, AppName: a.App,
		Healthcheck: spec.Healthcheck,
		SQLitePath:  spec.SQLitePath, ReplicaURL: a.ReplicaURL,
		SyncMs: cfg.Storage.SyncMs, ReadReplicas: true,
		ReadReplicaMaxLagS: spec.ReadReplicaMaxLagS,
		AppDir:             dir, SourceRef: ref, CommitSHA: a.SHA,
		CPUMillicores: spec.CPUMillicores, MemoryMB: spec.MemoryMB,
		Env: spec.Env, Shadow: true,
		Repo:   a.Repo,
		Domain: spec.Domain,
	}
	releaseID := "edge-" + shortSHA(a.SHA)
	inputs, ctr, port, ok := d.edgeReplicaInputs(a.Org, a.App, meta, cfg, dir, releaseID)
	if !ok {
		fail("inputs", fmt.Errorf("replica inputs ineligible"))
		return
	}
	s := d.edgeReplicas()
	if s == nil {
		fail("supervisor", fmt.Errorf("edge reads disabled"))
		return
	}
	st := s.Start(tenantKey(a.Org, a.App), a.Org, a.App, inputs, ctr, port, d.Runtime())
	if st.State == "error" || st.State == "missing_binary" {
		fail("start", fmt.Errorf("%s: %s", st.State, st.LastError))
		return
	}
	d.metaMu.Lock()
	d.appMeta[tenantKey(a.Org, a.App)] = meta
	d.metaMu.Unlock()
	d.audit.Record(AuditEvent{Type: "edge_shadow_deployed", OrgID: a.Org, AppName: a.App,
		Detail: fmt.Sprintf("sha=%s state=%s", a.SHA, st.State)})
	d.persistNow()
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// --- deploy-spec endpoint -------------------------------------------------

// handleDeploySpec serves the deploy-shaped config for one app so the
// CP can relay it to an assigned edge daemon (ADR-014). Read-only;
// env values cross the tunnel transiently exactly like a deploy
// payload — nothing is persisted CP-side.
func (d *Daemon) handleDeploySpec(w http.ResponseWriter, r *http.Request) {
	orgID, appName := r.URL.Query().Get("org_id"), r.URL.Query().Get("app_name")
	if orgID == "" {
		orgID = r.URL.Query().Get("org")
	}
	if appName == "" {
		appName = r.URL.Query().Get("app")
	}
	if err := validateTenantSlugs(orgID, appName); err != nil {
		writeHTTPError(w, http.StatusBadRequest, "org and app required")
		return
	}
	d.metaMu.RLock()
	meta, ok := d.appMeta[tenantKey(orgID, appName)]
	d.metaMu.RUnlock()
	if !ok || meta.Shadow {
		writeHTTPError(w, http.StatusNotFound, "app not deployed here")
		return
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{"deploy_spec": meta})
}

// noteCommitSHA records the gitops head SHA on app meta so replica
// wants can advertise a fetchable ref (edge replicas P3a).
func (d *Daemon) noteCommitSHA(orgID, appName, sha string) {
	if sha == "" {
		return
	}
	key := tenantKey(orgID, appName)
	d.metaMu.Lock()
	m, ok := d.appMeta[key]
	if !ok || m.Shadow {
		d.metaMu.Unlock()
		return
	}
	m.CommitSHA = sha
	d.appMeta[key] = m
	d.metaMu.Unlock()
	d.persistNow()
}
