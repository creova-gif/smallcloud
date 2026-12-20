package cp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Edge read replicas P3a (docs/adr/014-edge-replica-shadow-deploy.md):
// CP-driven placement of read replicas on other daemons. The primary
// daemon reports replica wants; CP auto-assigns an edge_reads-capable
// daemon and serves the assignment over the daemon-authed poll. The
// deploy spec is relayed transiently from the primary — never
// persisted (it carries sealed app env).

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
	UpdatedAt   int64  `json:"-"`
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
	State         string  `json:"state"` // pending|deploying|serving|stale|error
	LagSeconds    float64 `json:"lag_seconds"`
	LastSeenAt    int64   `json:"last_seen"`
}

// replicaStatusReport is a shadow daemon's health report riding the
// wants channel (edge_shadow.go posts {wants, replicas}).
type replicaStatusReport struct {
	Org        string  `json:"org"`
	App        string  `json:"app"`
	State      string  `json:"state"`
	LagSeconds float64 `json:"lag_seconds"`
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

// UpsertReplicaWants replaces the reporting daemon's want set (the
// report is a full snapshot, like bindings_snapshot) and reconciles
// assignments: wants that vanished drop their assignment so the edge
// daemon tears the shadow down on its next poll.
func (s *Store) UpsertReplicaWants(daemonID string, wants []ReplicaWant) {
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
	// Reconcile: an assignment lives only while its want does.
	for k, a := range s.replicaAssignments {
		w, ok := s.replicaWants[k]
		if !ok || w.DaemonID != a.PrimaryDaemon {
			delete(s.replicaAssignments, k)
			continue
		}
		if w.Repo != a.Repo || w.SHA != a.SHA || w.ReplicaURL != a.ReplicaURL {
			a.Repo, a.SHA, a.ReplicaURL = w.Repo, w.SHA, w.ReplicaURL
			a.ManagedBucket = w.Managed
			a.State = "pending"
			s.replicaAssignments[k] = a
		}
	}
	s.autoAssignReplicasLocked()
	s.persistLocked()
}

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
		if rep.State != "" {
			a.State = rep.State
		}
		a.LagSeconds = rep.LagSeconds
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

// handleDaemonReplicaWants accepts the primary daemon's want snapshot
// plus shadow-health reports, then reconciles assignments.
func (s *Server) handleDaemonReplicaWants(w http.ResponseWriter, r *http.Request) {
	d, err := s.daemonAuth(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		Wants    []ReplicaWant         `json:"wants"`
		Replicas []replicaStatusReport `json:"replicas"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxTaskBody)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	for i := range body.Wants {
		body.Wants[i].OrgID = strings.TrimSpace(body.Wants[i].OrgID)
		body.Wants[i].App = strings.TrimSpace(body.Wants[i].App)
	}
	s.store.UpsertReplicaWants(d.ID, body.Wants)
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
	writeJSON(w, http.StatusOK, map[string]any{"assignments": out})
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
