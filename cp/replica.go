package cp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Edge read replicas P3a/P3b (docs/adr/014, docs/adr/016): CP-driven
// placement of read replicas on other daemons plus fenced failover
// promotion. The primary daemon reports replica wants; CP
// auto-assigns an edge_reads-capable daemon and serves the assignment
// over the daemon-authed poll. The deploy spec is relayed transiently
// from the primary — never persisted (it carries sealed app env).
//
// P3b adds the fence: POST /v1/apps/{org}/{app}/promote issues a
// fence token (gated on primary-heartbeat staleness unless drill),
// the replica daemon promotes on its assignments poll, the previous
// primary demotes via the poll-carried demotions list (or a tunnel
// fast-path), and the cycle closes on a want-carried fence confirm +
// demotion ack → FailoverReceipt with split_brain_window_ms.

// ReplicaWant is one app's replication desire, reported by its primary
// daemon. OrgID is the org *name* (slug) — the same value the daemon
// uses for tenant keys and binding org_id.
type ReplicaWant struct {
	DaemonID    string `json:"-"`
	OrgID       string `json:"org"`
	App         string `json:"app"`
	Repo        string `json:"repo"`
	SHA         string `json:"sha"`
	ReplicaURL  string `json:"replica_url"`
	ReadReplica bool   `json:"read_replicas"`
	Managed     bool   `json:"managed_bucket"`
	// FenceToken is echoed by a promoted node so CP can confirm the
	// promotion survived a daemon restart (ADR-016).
	FenceToken string `json:"fence_token,omitempty"`
	// SteerAddr is the promoted writer's proxy address (ADR-017) —
	// published on wants so the steers poll list can reach a demoted
	// node even after the fence row has closed.
	SteerAddr string `json:"steer_addr,omitempty"`
	UpdatedAt int64  `json:"-"`
}

// ReplicaAssignment is one CP-issued placement row, keyed org/app —
// v1 places at most one edge replica per app.
type ReplicaAssignment struct {
	OrgID         string  `json:"org"`
	App           string  `json:"app"`
	PrimaryDaemon string  `json:"primary_daemon"`
	ReplicaDaemon string  `json:"replica_daemon"`
	Repo          string  `json:"repo"`
	SHA           string  `json:"sha"`
	ReplicaURL    string  `json:"replica_url"`
	ManagedBucket bool    `json:"managed_bucket"`
	State         string  `json:"state"` // pending|deploying|serving|stale|error|fenced|promoted
	LagSeconds    float64 `json:"lag_seconds"`
	LastSeenAt    int64   `json:"last_seen"`

	// P3b fence fields (ADR-016). FenceToken is minted by promote;
	// PrevPrimaryDaemon is the node ordered to demote; DemotedAt==0
	// on a fenced/promoted row means the row is "closing" — it exists
	// only to deliver the demotion.
	FenceToken        string `json:"fence_token,omitempty"`
	FencedAt          int64  `json:"fenced_at,omitempty"`
	PromotedAt        int64  `json:"promoted_at,omitempty"`
	DemotedAt         int64  `json:"demoted_at,omitempty"`
	Drill             bool   `json:"drill,omitempty"`
	PrevPrimaryDaemon string `json:"prev_primary_daemon,omitempty"`
	// SteerAddr is where the promoted writer can be reached (ADR-017),
	// learned from the shadow's pre-fence status reports — it rides the
	// demotion directive so the old primary proxies the domain instead
	// of deleting the route.
	SteerAddr string `json:"steer_addr,omitempty"`
}

// ReplicaDemotion is the CP→daemon directive telling a fenced
// previous-primary to stop writes, re-restore, and never resume.
// SteerAddr (ADR-017) is the promoted writer's proxy target — the
// demoted daemon keeps the domain and reverse-proxies to it.
type ReplicaDemotion struct {
	Org        string `json:"org"`
	App        string `json:"app"`
	FenceToken string `json:"fence_token"`
	SteerAddr  string `json:"steer_addr,omitempty"`
}

// ReplicaSteer is a CP-published proxy target for one app's domain —
// served on every assignments poll so demoted nodes learn (or
// re-learn) where the promoted writer lives (ADR-017).
type ReplicaSteer struct {
	Org       string `json:"org"`
	App       string `json:"app"`
	SteerAddr string `json:"steer_addr"`
}

// FailoverReceipt is the measured evidence a completed fence cycle
// emits — split_brain_window_ms is fence→demotion-ack, the window in
// which the old primary could still have accepted writes.
type FailoverReceipt struct {
	OrgID              string `json:"org_id"`
	App                string `json:"app"`
	FenceToken         string `json:"fence_token"`
	PrimaryDaemon      string `json:"primary_daemon"`
	PromotedDaemon     string `json:"promoted_daemon"`
	Drill              bool   `json:"drill"`
	FencedAt           int64  `json:"fenced_at"`
	PromotedAt         int64  `json:"promoted_at"`
	DemotedAt          int64  `json:"demoted_at"`
	SplitBrainWindowMs int64  `json:"split_brain_window_ms"`
}

// replicaStatusReport is a shadow daemon's health report riding the
// wants channel (edge_shadow.go posts {wants, replicas}).
type replicaStatusReport struct {
	Org        string  `json:"org"`
	App        string  `json:"app"`
	State      string  `json:"state"`
	LagSeconds float64 `json:"lag_seconds"`
	// SteerAddr is the shadow's advertised proxy target (ADR-017),
	// reported while still RO so the assignment knows where traffic
	// should go the moment a fence lands.
	SteerAddr string `json:"steer_addr,omitempty"`
}

const (
	replicaEdgeReadsTTL = 5 * time.Minute // caps assertion freshness
	replicaSpecCacheTTL = 10 * time.Minute
)

// cachedReplicaSpec is the transient deploy-spec cache — memory only,
// keyed org/app, invalidated on SHA change or TTL.
type cachedReplicaSpec struct {
	SHA       string
	Spec      json.RawMessage
	FetchedAt time.Time
}

// --- store methods -----------------------------------------------------

// NoteEdgeReadsCapability records that daemonID advertised edge_reads
// on its assignments poll. In-memory only: the assertion is refreshed
// every poll (~30s), so a restart just delays eligibility one cycle.
func (s *Store) NoteEdgeReadsCapability(daemonID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.edgeReads == nil {
		s.edgeReads = make(map[string]int64)
	}
	s.edgeReads[daemonID] = time.Now().Unix()
}

func (s *Store) edgeReadsFresh(daemonID string) bool {
	at, ok := s.edgeReads[daemonID]
	return ok && time.Now().Unix()-at < int64(replicaEdgeReadsTTL/time.Second)
}

// replicaDemotionAck is a primary daemon's report that it applied a
// demotion directive (its meta.Demoted is set). Posted on the wants
// channel; idempotent — the daemon re-reports until the row closes.
type replicaDemotionAck struct {
	Org string `json:"org"`
	App string `json:"app"`
}

// replicaClosing reports whether the assignment is mid-failover: a
// fence was issued and the cycle has not fully closed. The row must
// survive until BOTH halves land — the edge's promotion confirm
// (PromotedAt) and the previous primary's demotion ack (DemotedAt) —
// in either order. Closing early on the demotion ack would delete
// the fence row before the edge's next poll ever sees it: the shadow
// would be torn down with no promoted writer anywhere (ADR-016).
func replicaClosing(a ReplicaAssignment) bool {
	return a.FenceToken != "" && (a.PromotedAt == 0 || a.DemotedAt == 0)
}

// closeFailoverLocked writes the failover receipt and deletes the
// assignment — invoked when the second half of the fence cycle
// lands, whichever arrives last.
func (s *Store) closeFailoverLocked(key string, a ReplicaAssignment) {
	if s.failoverReceipts == nil {
		s.failoverReceipts = make([]FailoverReceipt, 0, 8)
	}
	s.failoverReceipts = append(s.failoverReceipts, FailoverReceipt{
		OrgID: a.OrgID, App: a.App, FenceToken: a.FenceToken,
		PrimaryDaemon: a.PrimaryDaemon, PromotedDaemon: a.ReplicaDaemon,
		Drill: a.Drill, FencedAt: a.FencedAt, PromotedAt: a.PromotedAt,
		DemotedAt: a.DemotedAt, SplitBrainWindowMs: (a.DemotedAt - a.FencedAt) * 1000,
	})
	// Bound the receipt log — newest last, cap at 50.
	if len(s.failoverReceipts) > 50 {
		s.failoverReceipts = s.failoverReceipts[len(s.failoverReceipts)-50:]
	}
	delete(s.replicaAssignments, key)
}

// UpsertReplicaWants replaces the reporting daemon's want set (the
// report is a full snapshot, like bindings_snapshot), applies its
// demotion acks, and reconciles assignments. Wants that vanished drop
// their assignment so the edge daemon tears the shadow down on its
// next poll — except closing rows, which persist until demotion ack.
func (s *Store) UpsertReplicaWants(daemonID string, wants []ReplicaWant, demoted []replicaDemotionAck) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replicaWants == nil {
		s.replicaWants = make(map[string]ReplicaWant)
	}
	if s.replicaAssignments == nil {
		s.replicaAssignments = make(map[string]ReplicaAssignment)
	}
	// Drop this daemon's previous wants, keep other primaries'.
	for k, w := range s.replicaWants {
		if w.DaemonID == daemonID {
			delete(s.replicaWants, k)
		}
	}
	now := time.Now().Unix()
	for _, w := range wants {
		// Org names are self-asserted by the daemon — only wants for
		// orgs that actually exist can ever produce an assignment.
		if !s.orgNameExistsLocked(w.OrgID) {
			continue
		}
		w.DaemonID = daemonID
		w.UpdatedAt = now
		s.replicaWants[w.OrgID+"/"+w.App] = w
	}
	s.reconcileReplicaAssignmentsLocked(now)
	// Demotion acks run after reconcile so a closing row is still
	// present to receive them; acking may delete the row, after which
	// auto-assign can place the promoted node's fresh want.
	for _, dm := range demoted {
		s.ackReplicaDemotionLocked(daemonID, dm.Org, dm.App, now)
	}
	s.autoAssignReplicasLocked()
	s.persistLocked()
}

// reconcileReplicaAssignmentsLocked refreshes every assignment from
// the freshest want for its org/app. Three regimes:
//
//   - closing (fence issued, demotion unacked): only a want from the
//     replica daemon carrying the fence token confirms promotion;
//     everything else is ignored until the ack deletes the row.
//   - normal: want vanished → drop; want moved to another daemon →
//     transfer primary (redeploy/failback without a fence); spec drift
//     → reset to pending.
func (s *Store) reconcileReplicaAssignmentsLocked(now int64) {
	for k, a := range s.replicaAssignments {
		if replicaClosing(a) {
			// Promotion confirm: the replica daemon reports the app
			// want with the fence token it was issued.
			for _, w := range s.replicaWants {
				if w.OrgID+"/"+w.App != k {
					continue
				}
				if w.DaemonID == a.ReplicaDaemon && w.FenceToken != "" &&
					w.FenceToken == a.FenceToken && a.State == "fenced" {
					a.State = "promoted"
					a.PromotedAt = now
					if a.DemotedAt != 0 {
						// Demotion acked first — this confirm is the
						// second half of the cycle; close it now.
						s.closeFailoverLocked(k, a)
					} else {
						s.replicaAssignments[k] = a
					}
				}
				break
			}
			continue
		}
		// Freshest want for this org/app across all daemons.
		var best *ReplicaWant
		for _, w := range s.replicaWants {
			if w.OrgID+"/"+w.App != k {
				continue
			}
			if best == nil || w.UpdatedAt > best.UpdatedAt {
				wc := w
				best = &wc
			}
		}
		if best == nil {
			delete(s.replicaAssignments, k)
			continue
		}
		if best.DaemonID != a.PrimaryDaemon {
			// Primary moved without a fence (redeploy on another node,
			// daemon re-register): transfer rather than teardown — the
			// edge keeps its shadow and the new primary's wants drive
			// the next assignment cycle.
			a.PrimaryDaemon = best.DaemonID
			a.State = "pending"
			a.FenceToken, a.FencedAt, a.PromotedAt, a.DemotedAt = "", 0, 0, 0
			a.Drill, a.PrevPrimaryDaemon = false, ""
		}
		if best.Repo != a.Repo || best.SHA != a.SHA || best.ReplicaURL != a.ReplicaURL {
			a.Repo, a.SHA, a.ReplicaURL = best.Repo, best.SHA, best.ReplicaURL
			a.ManagedBucket = best.Managed
			a.State = "pending"
		}
		s.replicaAssignments[k] = a
	}
}

// PromoteReplica fences the app's replica assignment for failover
// (ADR-016). Gates: a live assignment must exist; the primary daemon
// must be heartbeat-stale unless this is a drill. Already-fenced rows
// return idempotently — a retried promote never mints a second token.
func (s *Store) PromoteReplica(orgName, app string, drill bool) (ReplicaAssignment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.replicaAssignments[orgName+"/"+app]
	if !ok {
		return ReplicaAssignment{}, ErrNoReplicaAssignment
	}
	if replicaClosing(a) || a.State == "promoted" {
		return a, nil
	}
	if !drill && s.daemonOnlineLocked(a.PrimaryDaemon) {
		return ReplicaAssignment{}, ErrPrimaryHealthy
	}
	now := time.Now().Unix()
	a.State = "fenced"
	a.FenceToken = newID("fence")
	a.FencedAt = now
	a.Drill = drill
	a.PrevPrimaryDaemon = a.PrimaryDaemon
	s.replicaAssignments[orgName+"/"+app] = a
	s.persistLocked()
	return a, nil
}

// DemotionsFor returns the demotion directives owed to daemonID —
// rows it must fence off as previous primary. Served on every
// assignments poll so a returning primary hears it without the
// edge_reads capability.
func (s *Store) DemotionsFor(daemonID string) []ReplicaDemotion {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ReplicaDemotion
	for _, a := range s.replicaAssignments {
		if a.PrevPrimaryDaemon == daemonID && a.DemotedAt == 0 && replicaClosing(a) {
			out = append(out, ReplicaDemotion{Org: a.OrgID, App: a.App, FenceToken: a.FenceToken, SteerAddr: s.steerAddrForLocked(a.OrgID+"/"+a.App, a.FenceToken, a.SteerAddr)})
		}
	}
	return out
}

// steerAddrFor is the locked entry point for callers outside the
// store lock (the tunnel-relay demote path).
func (s *Store) steerAddrFor(key, fenceToken, fallback string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steerAddrForLocked(key, fenceToken, fallback)
}

// steerAddrForLocked prefers the want that confirms THIS fence — only
// the promoted node's post-fence want carries the new writer's
// address. The standing want's SteerAddr belongs to the writer being
// demoted (steering there would proxy the domain to its own dead
// container), and the assignment fallback is the shadow's RO upstream
// — a bridge that stays alive until promotion halts it (ADR-017).
// Caller must hold s.mu.
func (s *Store) steerAddrForLocked(key, fenceToken, fallback string) string {
	if w, ok := s.replicaWants[key]; ok && w.FenceToken == fenceToken && w.SteerAddr != "" {
		return w.SteerAddr
	}
	return fallback
}

// ackReplicaDemotionLocked stamps the demotion. The row closes —
// receipt written, assignment deleted — only when the edge has also
// confirmed promotion; an early ack (the common drill case, where
// the tunnel demote lands in milliseconds) must leave the fence row
// in place so the edge's next poll still sees state=fenced.
func (s *Store) ackReplicaDemotionLocked(daemonID, org, app string, now int64) {
	key := org + "/" + app
	a, ok := s.replicaAssignments[key]
	if !ok || a.PrevPrimaryDaemon != daemonID || a.DemotedAt != 0 || !replicaClosing(a) {
		return
	}
	a.DemotedAt = now
	s.replicaAssignments[key] = a
	if a.PromotedAt != 0 {
		s.closeFailoverLocked(key, a)
	}
}

// SteerAddrs publishes every advertised steer target (ADR-017) —
// sourced from replica wants, which outlive the fence row, so a
// demoted node learns the promoted writer's address even after the
// failover receipt closed the assignment.
func (s *Store) SteerAddrs() []ReplicaSteer {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ReplicaSteer
	for key, w := range s.replicaWants {
		if w.SteerAddr == "" {
			continue
		}
		org, app, _ := strings.Cut(key, "/")
		out = append(out, ReplicaSteer{Org: org, App: app, SteerAddr: w.SteerAddr})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Org != out[j].Org {
			return out[i].Org < out[j].Org
		}
		return out[i].App < out[j].App
	})
	return out
}

// FailoverReceiptsFor returns persisted failover receipts for one
// app, newest first.
func (s *Store) FailoverReceiptsFor(orgName, app string) []FailoverReceipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []FailoverReceipt
	for i := len(s.failoverReceipts) - 1; i >= 0; i-- {
		r := s.failoverReceipts[i]
		if r.OrgID == orgName && r.App == app {
			out = append(out, r)
		}
	}
	return out
}

var (
	ErrNoReplicaAssignment = errors.New("no replica assignment for app")
	ErrPrimaryHealthy      = errors.New("primary daemon heartbeat is fresh")
)

// autoAssignReplicasLocked creates assignments for eligible wants.
// v1 gates: managed-bucket replica URL only (CP holds those creds),
// gitops source only (repo+sha required — tar uploads have no
// fetchable ref), and the replica daemon must differ from the
// primary's (same-node replicas already exist via the local path).
func (s *Store) autoAssignReplicasLocked() {
	// Wants carry the org *name* (daemon tenant key); LinkedDaemon.OrgID
	// is the org *ID* — resolve once per call.
	orgIDByName := make(map[string]string, len(s.Orgs))
	for _, o := range s.Orgs {
		orgIDByName[o.Name] = o.ID
	}
	for key, w := range s.replicaWants {
		if !w.ReadReplica || !w.Managed || w.Repo == "" || w.SHA == "" {
			continue
		}
		if _, exists := s.replicaAssignments[key]; exists {
			continue
		}
		wantOrgID, ok := orgIDByName[w.OrgID]
		if !ok {
			continue
		}
		// Hosted-compute orgs stay gated like every other relay path
		// (THREAT_MODEL §4.2) — no replica placement until isolation
		// is lifted.
		if org, ok := s.Orgs[wantOrgID]; ok && org.Compute == "hosted" && !s.hostedEnabled {
			continue
		}
		best := ""
		bestLoad := int(^uint(0) >> 1)
		for id, d := range s.Daemons {
			if d.OrgID != wantOrgID || id == w.DaemonID {
				continue
			}
			if !s.edgeReadsFresh(id) || !s.daemonOnlineLocked(id) {
				continue
			}
			load := 0
			for _, a := range s.replicaAssignments {
				if a.ReplicaDaemon == id {
					load++
				}
			}
			if load < bestLoad {
				best, bestLoad = id, load
			}
		}
		if best == "" {
			continue
		}
		s.replicaAssignments[key] = ReplicaAssignment{
			OrgID: w.OrgID, App: w.App,
			PrimaryDaemon: w.DaemonID, ReplicaDaemon: best,
			Repo: w.Repo, SHA: w.SHA, ReplicaURL: w.ReplicaURL,
			ManagedBucket: w.Managed, State: "pending",
			LastSeenAt: time.Now().Unix(),
		}
	}
}

// orgNameExistsLocked reports whether an org with this name (slug)
// exists. Daemon-reported org IDs are names, not org_xxx IDs.
func (s *Store) orgNameExistsLocked(name string) bool {
	for _, o := range s.Orgs {
		if o.Name == name {
			return true
		}
	}
	return false
}

func (s *Store) daemonOnlineLocked(daemonID string) bool {
	d, ok := s.Daemons[daemonID]
	if !ok {
		return false
	}
	seen, err := time.Parse(time.RFC3339, d.LastSeenAt)
	return err == nil && time.Since(seen) < 90*time.Second
}

// UpdateReplicaStatuses applies a shadow daemon's health reports.
// Reports are keyed by org/app on the reporting (replica) daemon.
func (s *Store) UpdateReplicaStatuses(daemonID string, reports []replicaStatusReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replicaAssignments == nil {
		return
	}
	changed := false
	now := time.Now().Unix()
	for _, rep := range reports {
		key := rep.Org + "/" + rep.App
		a, ok := s.replicaAssignments[key]
		if !ok || a.ReplicaDaemon != daemonID {
			continue
		}
		// Fence lifecycle owns state until the row closes — the
		// shadow keeps reporting "serving" until its next poll flips
		// it to promoted, and overwriting fenced/promoted with a
		// health state would both strand the demotion and break the
		// want-confirm match (ADR-016).
		if a.FenceToken != "" {
			continue
		}
		if rep.State != "" {
			a.State = rep.State
		}
		a.LagSeconds = rep.LagSeconds
		// Steering addr refreshes while the row is live — once fenced
		// the value is frozen (the shadow's last pre-fence report is
		// what the demotion carries).
		if rep.SteerAddr != "" {
			a.SteerAddr = rep.SteerAddr
		}
		a.LastSeenAt = now
		s.replicaAssignments[key] = a
		changed = true
	}
	if changed {
		s.persistLocked()
	}
}

// ReplicaAssignmentsFor returns live assignments for a daemon.
func (s *Store) ReplicaAssignmentsFor(daemonID string) []ReplicaAssignment {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]ReplicaAssignment, 0)
	for _, a := range s.replicaAssignments {
		if a.ReplicaDaemon == daemonID {
			out = append(out, a)
		}
	}
	return out
}

// ReplicaSpecCache returns the cached deploy spec for org/app when it
// matches sha and is fresh; ok=false means the caller must relay.
func (s *Store) ReplicaSpecCache(orgID, app, sha string) (json.RawMessage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.replicaSpecs[orgID+"/"+app]
	if !ok || c.SHA != sha || time.Since(c.FetchedAt) > replicaSpecCacheTTL {
		return nil, false
	}
	return c.Spec, true
}

// StoreReplicaSpec caches a fetched deploy spec (transient — never
// written to the durable snapshot).
func (s *Store) StoreReplicaSpec(orgID, app, sha string, spec json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replicaSpecs == nil {
		s.replicaSpecs = make(map[string]cachedReplicaSpec)
	}
	s.replicaSpecs[orgID+"/"+app] = cachedReplicaSpec{
		SHA: sha, Spec: spec, FetchedAt: time.Now(),
	}
}

// setHostedEnabled mirrors the server's §4.2 gate for store-level
// checks (auto-assign runs under the store lock).
func (s *Store) setHostedEnabled(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hostedEnabled = on
}

// --- handlers ----------------------------------------------------------

// handleDaemonReplicaWants accepts the primary daemon's want snapshot,
// shadow-health reports, and demotion acks, then reconciles
// assignments.
func (s *Server) handleDaemonReplicaWants(w http.ResponseWriter, r *http.Request) {
	d, err := s.daemonAuth(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Wants    []ReplicaWant         `json:"wants"`
		Replicas []replicaStatusReport `json:"replicas"`
		Demoted  []replicaDemotionAck  `json:"demoted"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxTaskBody)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	for i := range body.Wants {
		body.Wants[i].OrgID = strings.TrimSpace(body.Wants[i].OrgID)
		body.Wants[i].App = strings.TrimSpace(body.Wants[i].App)
	}
	s.store.UpsertReplicaWants(d.ID, body.Wants, body.Demoted)
	s.store.UpdateReplicaStatuses(d.ID, body.Replicas)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleDaemonReplicaAssignments serves this daemon's assignment rows,
// embedding the deploy spec relayed from the primary (transient).
func (s *Server) handleDaemonReplicaAssignments(w http.ResponseWriter, r *http.Request) {
	d, err := s.daemonAuth(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	// Capability is self-asserted on this poll (bounded like
	// repoClaims): only daemons that ask get assignments, and only
	// while they keep polling.
	caps := r.URL.Query().Get("caps")
	if strings.Contains(caps, "edge_reads") {
		s.store.NoteEdgeReadsCapability(d.ID)
	}
	rows := s.store.ReplicaAssignmentsFor(d.ID)
	type outRow struct {
		ReplicaAssignment
		DeploySpec json.RawMessage `json:"deploy_spec,omitempty"`
	}
	out := make([]outRow, 0, len(rows))
	for _, a := range rows {
		row := outRow{ReplicaAssignment: a}
		if spec, ok := s.store.ReplicaSpecCache(a.OrgID, a.App, a.SHA); ok {
			row.DeploySpec = spec
		} else if raw := s.fetchDeploySpec(r.Context(), a.PrimaryDaemon, a.OrgID, a.App); len(raw) > 0 {
			row.DeploySpec = raw
			s.store.StoreReplicaSpec(a.OrgID, a.App, a.SHA, raw)
		}
		out = append(out, row)
	}
	// Demotion directives ride every poll — a fenced previous primary
	// hears its orders even without the edge_reads capability (ADR-016).
	writeJSON(w, http.StatusOK, map[string]any{
		"assignments": out,
		"demotions":   s.store.DemotionsFor(d.ID),
		"steers":      s.store.SteerAddrs(),
	})
}

// handleAppPromote is the P3b fence endpoint (ADR-016): account-authed,
// org-scoped like every app route. It issues the fence token the edge
// daemon must present (via its want) to confirm promotion, and orders
// the previous primary to demote — immediately over the tunnel when
// reachable, durably via the assignments poll regardless.
func (s *Server) handleAppPromote(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	org := s.appOrg(w, acct, r.PathValue("org"))
	if org == nil {
		return
	}
	var body struct {
		Drill bool `json:"drill"`
	}
	// Empty body is a normal promote; decode errors on malformed JSON.
	if r.Body != nil && r.ContentLength != 0 {
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	a, err := s.store.PromoteReplica(org.Name, r.PathValue("app"), body.Drill)
	if err != nil {
		switch {
		case errors.Is(err, ErrNoReplicaAssignment):
			writeErr(w, http.StatusNotFound, "no replica assignment for app")
		case errors.Is(err, ErrPrimaryHealthy):
			writeErr(w, http.StatusConflict, "primary daemon is still healthy — pass drill:true to rehearse anyway")
		default:
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	// Fast path: order the demotion over the tunnel now. Best-effort —
	// a dead primary simply never answers; the poll-carried demotion
	// remains the durable backstop.
	go s.relayReplicaDemote(a)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":       a.State,
		"assignment":   a,
		"fence_token":  a.FenceToken,
		"failover_url": "/v1/apps/" + url.PathEscape(org.Name) + "/" + url.PathEscape(a.App) + "/failover",
	})
}

// handleAppFailover returns persisted failover receipts for the app —
// the drill/evidence surface for P3b (ADR-016).
func (s *Server) handleAppFailover(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	org := s.appOrg(w, acct, r.PathValue("org"))
	if org == nil {
		return
	}
	receipts := s.store.FailoverReceiptsFor(org.Name, r.PathValue("app"))
	if receipts == nil {
		receipts = []FailoverReceipt{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"receipts": receipts})
}

// relayReplicaDemote enqueues a demote task to the fenced previous
// primary over the tunnel — the fast path that makes drills measure a
// sub-second window instead of a poll interval. Fire-and-forget: the
// caller already got its fence; demotion completion is proven by the
// daemon's wants-channel ack, not this response.
func (s *Server) relayReplicaDemote(a ReplicaAssignment) {
	if a.PrevPrimaryDaemon == "" {
		return
	}
	daemon := s.store.DaemonByID(a.PrevPrimaryDaemon)
	if daemon == nil {
		return
	}
	body, _ := json.Marshal(map[string]string{
		"org_id": a.OrgID, "app_name": a.App, "fence_token": a.FenceToken,
		"steer_addr": s.store.steerAddrFor(a.OrgID+"/"+a.App, a.FenceToken, a.SteerAddr),
	})
	task := TunnelTask{ID: newID("task"), Method: http.MethodPost,
		Path: "/v1/internal/demote",
		Headers: map[string]string{
			"Authorization": "Bearer " + daemon.RelaySecret,
			"Content-Type":  "application/json",
		},
		Body: body}
	ch, err := s.store.Enqueue(a.PrevPrimaryDaemon, task)
	if err != nil {
		return
	}
	select {
	case <-ch:
	case <-time.After(15 * time.Second):
		s.store.CancelTask(task.ID)
	}
}

// fetchDeploySpec relays GET /v1/internal/deploy-spec to the primary
// daemon over the tunnel and returns the raw deploy_spec object.
// Returns nil on any failure — the assignment stays pending and the
// edge daemon retries on its next poll.
func (s *Server) fetchDeploySpec(ctx context.Context, primaryDaemonID, orgID, app string) json.RawMessage {
	if primaryDaemonID == "" {
		return nil
	}
	daemon := s.store.DaemonByID(primaryDaemonID)
	if daemon == nil {
		return nil
	}
	path := "/v1/internal/deploy-spec?" + url.Values{
		"org_id": {orgID}, "app_name": {app},
	}.Encode()
	task := TunnelTask{ID: newID("task"), Method: http.MethodGet, Path: path,
		Headers: map[string]string{
			"Authorization": "Bearer " + daemon.RelaySecret,
		}}
	ch, err := s.store.Enqueue(primaryDaemonID, task)
	if err != nil {
		return nil
	}
	select {
	case res := <-ch:
		if res.Error != "" || res.Status != http.StatusOK {
			return nil
		}
		var body struct {
			DeploySpec json.RawMessage `json:"deploy_spec"`
		}
		if err := json.Unmarshal(res.Body, &body); err != nil || len(body.DeploySpec) == 0 {
			return nil
		}
		return body.DeploySpec
	case <-time.After(20 * time.Second):
		s.store.CancelTask(task.ID)
		return nil
	case <-ctx.Done():
		s.store.CancelTask(task.ID)
		return nil
	}
}
