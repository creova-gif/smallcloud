package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/creova-gif/smallcloud/pkg/config"
)

// Edge read replicas (docs/designs/edge-read-replicas.md, phase 1).
// A flagged daemon keeps a litestream-restored copy of an opted-in
// app's SQLite and serves the same image against it read-only
// (SC_READ_REPLICA=1). Traffic is NOT split in P1 — the replica binds
// its own port for validation; Caddy GET/HEAD split is phase 2.

// EdgeReplicaStatus is the declared state surfaced on AppStatus.
// syncing|serving|stale|missing_binary|no_replica|error are honest
// states, not failures.
type EdgeReplicaStatus struct {
	State      string  `json:"state"`
	Upstream   string  `json:"upstream,omitempty"`
	LagSeconds float64 `json:"lag_seconds"`
	Restores   int     `json:"restores"`
	RestoredAt string  `json:"restored_at,omitempty"`
	LastError  string  `json:"last_error,omitempty"`
}

// edgeReplicaInterval derives the restore cadence from the app's
// replicate sync interval: 10× sync, floor 5s, cap 60s.
func edgeReplicaInterval(syncMs int) time.Duration {
	if syncMs <= 0 {
		syncMs = 1000
	}
	d := time.Duration(syncMs) * time.Millisecond * 10
	if d < 5*time.Second {
		return 5 * time.Second
	}
	if d > 60*time.Second {
		return 60 * time.Second
	}
	return d
}

// edgeReadsEnabled is the daemon-level gate: only daemons opted in via
// SMALLCLOUD_EDGE_READS=1 host read replicas.
func edgeReadsEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SMALLCLOUD_EDGE_READS")))
	return v == "1" || v == "true" || v == "yes"
}

type edgeReplica struct {
	key      string
	orgID    string
	appName  string
	spec     ReplicaSpec
	ymlPath  string
	dbPath   string // restored replica file on the host
	interval time.Duration
	ctr      ContainerSpec
	port     int
	rt       ContainerRuntime

	mu         sync.Mutex
	cancel     context.CancelFunc
	stop       bool
	state      string
	lastErr    string
	restores   int
	restoredAt time.Time // last content change
	lastSyncAt time.Time // last successful restore (freshness signal)
	lastHash   string
	upstream   string
	started    bool // RO container currently running
}

// EdgeReplicaSupervisor owns per-app restore loops + RO containers.
// releasePort is invoked when a replica is removed so the daemon's
// port reservation doesn't leak.
type EdgeReplicaSupervisor struct {
	mu          sync.Mutex
	reps        map[string]*edgeReplica
	bin         string
	noBin       bool
	stateDir    string
	replicaRoot string
	audit       func(AuditEvent)
	releasePort func(int)
	intervalFor func(syncMs int) time.Duration
}

func NewEdgeReplicaSupervisor(stateDir, replicaRoot string, audit func(AuditEvent), releasePort func(int)) *EdgeReplicaSupervisor {
	return &EdgeReplicaSupervisor{
		reps:        make(map[string]*edgeReplica),
		stateDir:    stateDir,
		replicaRoot: replicaRoot,
		audit:       audit,
		releasePort: releasePort,
		intervalFor: edgeReplicaInterval,
	}
}

// SetBin forces the litestream binary path (tests + SMALLCLOUD_LITESTREAM_BIN).
func (s *EdgeReplicaSupervisor) SetBin(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bin = path
	s.noBin = false
}

func (s *EdgeReplicaSupervisor) binary() string {
	if s.bin != "" {
		return s.bin
	}
	if env := strings.TrimSpace(os.Getenv("SMALLCLOUD_LITESTREAM_BIN")); env != "" {
		s.bin = env
		return s.bin
	}
	p, err := exec.LookPath("litestream")
	if err != nil {
		s.noBin = true
		return ""
	}
	s.bin = p
	return s.bin
}

// Start (re)launches the edge replica for an app. Any existing replica
// is stopped first — a redeploy changes image, port, and creds.
// Declared states mirror the replicate supervisor: never an error that
// blocks a deploy.
func (s *EdgeReplicaSupervisor) Start(key, orgID, appName string, spec ReplicaSpec, ctr ContainerSpec, port int, rt ContainerRuntime) EdgeReplicaStatus {
	s.mu.Lock()
	if old, ok := s.reps[key]; ok {
		s.mu.Unlock()
		s.stopReplica(old)
		s.mu.Lock()
	}
	if spec.ReplicaURL == "" {
		s.reps[key] = &edgeReplica{key: key, state: "no_replica"}
		s.mu.Unlock()
		return EdgeReplicaStatus{State: "no_replica"}
	}
	bin := s.binary()
	if bin == "" {
		s.reps[key] = &edgeReplica{key: key, spec: spec, state: "missing_binary",
			lastErr: "litestream binary not found"}
		s.mu.Unlock()
		return EdgeReplicaStatus{State: "missing_binary", LastError: "litestream binary not found"}
	}
	if spec.DBPath == "" || strings.TrimSpace(ctr.AppDir) == "" {
		s.reps[key] = &edgeReplica{key: key, spec: spec, state: "no_replica",
			lastErr: "missing db path or app dir"}
		s.mu.Unlock()
		return EdgeReplicaStatus{State: "no_replica", LastError: "missing db path or app dir"}
	}

	ymlPath := filepath.Join(s.stateDir, "edge", key+".yml")
	if err := os.MkdirAll(filepath.Dir(ymlPath), 0o755); err != nil {
		s.mu.Unlock()
		return EdgeReplicaStatus{State: "error", LastError: err.Error()}
	}
	if err := os.WriteFile(ymlPath, []byte(renderLitestreamYML(spec)), 0o600); err != nil {
		s.mu.Unlock()
		return EdgeReplicaStatus{State: "error", LastError: err.Error()}
	}
	dbDir := filepath.Join(s.replicaRoot, "edge", orgID, appName)
	if err := os.MkdirAll(dbDir, 0o750); err != nil {
		s.mu.Unlock()
		return EdgeReplicaStatus{State: "error", LastError: err.Error()}
	}
	dbPath := filepath.Join(dbDir, filepath.Base(strings.TrimSpace(ctr.SQLitePath)))
	if dbPath == dbDir+string(filepath.Separator) {
		s.mu.Unlock()
		return EdgeReplicaStatus{State: "error", LastError: "invalid sqlite path"}
	}

	interval := s.intervalFor(spec.SyncMs)
	e := &edgeReplica{
		key: key, orgID: orgID, appName: appName, spec: spec,
		ymlPath: ymlPath, dbPath: dbPath, interval: interval,
		ctr: ctr, port: port, rt: rt, state: "syncing",
	}
	s.reps[key] = e
	s.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	e.cancel = cancel
	e.mu.Unlock()
	go e.loop(ctx, bin)

	s.mu.Lock()
	st := e.status()
	s.mu.Unlock()
	return st
}

// loop runs restore on the derived interval; the first pass is
// immediate so a fresh deploy doesn't wait a full period.
func (e *edgeReplica) loop(ctx context.Context, bin string) {
	e.syncOnce(ctx, bin)
	t := time.NewTicker(e.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.syncOnce(ctx, bin)
		}
	}
}

// syncOnce restores the latest replica generation to a temp file and
// atomically swaps it in only when content changed — identical
// generations never restart the RO container.
func (e *edgeReplica) syncOnce(ctx context.Context, bin string) {
	tmp := e.dbPath + ".incoming"
	_ = os.Remove(tmp)
	// litestream restore requires a positional DB_PATH (or REPLICA_URL) —
	// -config alone is a usage error ("database path or replica URL
	// required"). Passing the configured path makes litestream resolve
	// the replica + credentials from the generated yml.
	cmd := exec.CommandContext(ctx, bin, "restore", "-config", e.ymlPath, "-o", tmp, e.spec.DBPath)
	out, err := cmd.CombinedOutput()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stop {
		return
	}
	if err != nil {
		e.lastErr = fmt.Sprintf("restore: %v: %s", err, strings.TrimSpace(string(out)))
		if e.restores > 0 {
			e.state = "stale"
		}
		return
	}
	sum := sha256.New()
	f, ferr := os.Open(tmp)
	if ferr != nil {
		e.lastErr = "restore output unreadable: " + ferr.Error()
		if e.restores > 0 {
			e.state = "stale"
		}
		return
	}
	_, _ = io.Copy(sum, f)
	_ = f.Close()
	hash := hex.EncodeToString(sum.Sum(nil))

	e.lastSyncAt = time.Now().UTC()
	if hash == e.lastHash {
		// Identical generation — keep serving, discard the temp file.
		_ = os.Remove(tmp)
		e.state = "serving"
		e.lastErr = ""
		return
	}
	if err := os.Rename(tmp, e.dbPath); err != nil {
		e.lastErr = "swap restored db: " + err.Error()
		if e.restores > 0 {
			e.state = "stale"
		}
		return
	}
	e.lastHash = hash
	e.restores++
	e.restoredAt = time.Now().UTC()
	e.lastErr = ""

	if !e.started {
		if err := e.startContainer(); err != nil {
			e.state = "error"
			e.lastErr = "container start: " + err.Error()
			return
		}
		e.started = true
		e.state = "serving"
		return
	}
	// New generation — bounce the RO container so it reopens the file.
	_ = e.rt.Stop(context.Background(), e.orgID, e.appName, e.ctr.ReleaseID)
	if err := e.startContainer(); err != nil {
		e.state = "error"
		e.lastErr = "container restart: " + err.Error()
		return
	}
	e.state = "serving"
}

func (e *edgeReplica) startContainer() error {
	// A container surviving a daemon restart still holds the name and
	// port, and the supervisor has no record of it — docker run would
	// fail on the name conflict while the stale container keeps serving
	// an old db inode. Replace it: the spec is identical and the RO
	// container must reopen the freshly swapped file.
	if running, err := e.rt.Running(context.Background(), e.orgID, e.appName, e.ctr.ReleaseID); err == nil && running {
		_ = e.rt.Stop(context.Background(), e.orgID, e.appName, e.ctr.ReleaseID)
	}
	up, err := e.rt.Start(context.Background(), e.ctr)
	if err != nil {
		return err
	}
	e.upstream = up
	return nil
}

// stopReplica halts the loop and the RO container without forgetting
// the entry (status still reports the last state).
func (s *EdgeReplicaSupervisor) stopReplica(e *edgeReplica) {
	e.mu.Lock()
	e.stop = true
	cancel := e.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if e.rt != nil && e.ctr.ReleaseID != "" {
		_ = e.rt.Stop(context.Background(), e.orgID, e.appName, e.ctr.ReleaseID)
	}
}

// Halt stops the replica's restore loop and RO container for a P3b
// promotion (ADR-016) but keeps the entry, the restored DB file, and
// the rendered yml — the promoted node's writer container and
// litestream child take over those paths. State reports "halted" so
// read-routing never selects the dead upstream. Returns the halted
// entry (db path, port reservation, yml) or nil when no replica
// exists for the key.
func (s *EdgeReplicaSupervisor) Halt(key string) *edgeReplica {
	s.mu.Lock()
	e, ok := s.reps[key]
	s.mu.Unlock()
	if !ok {
		return nil
	}
	s.stopReplica(e)
	e.mu.Lock()
	e.state = "halted"
	e.mu.Unlock()
	return e
}

// Release drops a halted entry after promotion (ADR-016): stops any
// leftover state, frees the port reservation, and deletes the rendered
// restore config — but KEEPS the restored DB file, which the promoted
// node's writer container and litestream child now own. Remove would
// delete that live database.
func (s *EdgeReplicaSupervisor) Release(key string) {
	s.mu.Lock()
	e, ok := s.reps[key]
	delete(s.reps, key)
	s.mu.Unlock()
	if !ok {
		return
	}
	s.stopReplica(e)
	if s.releasePort != nil && e.port > 0 {
		s.releasePort(e.port)
	}
	_ = os.Remove(e.ymlPath)
	_ = os.Remove(e.dbPath + ".incoming")
}

// Remove stops the replica, releases its port reservation, and deletes
// the rendered config (it can embed replica credentials).
func (s *EdgeReplicaSupervisor) Remove(key string) {
	s.mu.Lock()
	e, ok := s.reps[key]
	delete(s.reps, key)
	s.mu.Unlock()
	if !ok {
		return
	}
	s.stopReplica(e)
	if s.releasePort != nil && e.port > 0 {
		s.releasePort(e.port)
	}
	_ = os.Remove(e.ymlPath)
	_ = os.Remove(e.dbPath)
	_ = os.Remove(e.dbPath + ".incoming")
}

// Status reports the declared state; absent = never configured.
func (s *EdgeReplicaSupervisor) Status(key string) *EdgeReplicaStatus {
	s.mu.Lock()
	e, ok := s.reps[key]
	s.mu.Unlock()
	if !ok {
		return nil
	}
	st := e.status()
	return &st
}

func (e *edgeReplica) status() EdgeReplicaStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := EdgeReplicaStatus{
		State: e.state, Upstream: e.upstream, Restores: e.restores,
		LastError: e.lastErr,
	}
	if !e.restoredAt.IsZero() {
		st.RestoredAt = e.restoredAt.Format(time.RFC3339)
	}
	// Lag = time since the replica last confirmed freshness with the
	// replica_url — NOT since the data last changed. An idle app whose
	// replica is current must not look stale.
	fresh := e.lastSyncAt
	if fresh.IsZero() {
		fresh = e.restoredAt
	}
	if !fresh.IsZero() {
		st.LagSeconds = time.Since(fresh).Seconds()
	}
	return st
}

// Shutdown stops all replicas (daemon stop path).
func (s *EdgeReplicaSupervisor) Shutdown() {
	s.mu.Lock()
	reps := make([]*edgeReplica, 0, len(s.reps))
	for _, e := range s.reps {
		reps = append(reps, e)
	}
	s.mu.Unlock()
	for _, e := range reps {
		s.stopReplica(e)
	}
}

// --- daemon wiring ----------------------------------------------------

// edgeReplicas returns the edge supervisor, or nil until SetStateDir.
func (d *Daemon) edgeReplicas() *EdgeReplicaSupervisor {
	return d.edgeReps.Load()
}

func (d *Daemon) edgeReplicaStatus(key string) *EdgeReplicaStatus {
	if s := d.edgeReplicas(); s != nil {
		return s.Status(key)
	}
	return nil
}

func (d *Daemon) stopEdgeReplica(orgID, appName string) {
	if s := d.edgeReplicas(); s != nil {
		s.Remove(tenantKey(orgID, appName))
	}
}

// edgeReplicaContainerSpec builds the read-only container spec: same
// image inputs as the primary release, restored DB mounted :ro, and
// SC_READ_REPLICA=1 so template apps open the DB read-only. ReleaseID
// gets a "-ro" suffix — it can never collide with a real release.
func (d *Daemon) edgeReplicaContainerSpec(cfg *config.Config, buildDir, releaseID, hostDBPath string, port int) ContainerSpec {
	env := d.containerEnv(cfg.App.OrgID, cfg.App.Name, cfg.Env)
	ro := make(map[string]string, len(env)+1)
	for k, v := range env {
		ro[k] = v
	}
	ro["SC_READ_REPLICA"] = "1"
	return ContainerSpec{
		OrgID:          cfg.App.OrgID,
		AppName:        cfg.App.Name,
		ReleaseID:      releaseID + "-ro",
		AppDir:         buildDir,
		Port:           port,
		CPUMillicores:  cfg.Resources.CPUMillicores,
		MemoryMB:       cfg.Resources.MemoryMB,
		SQLitePath:     cfg.Storage.SQLitePath,
		SQLiteHostPath: hostDBPath,
		SQLiteReadOnly: true,
		Healthcheck:    cfg.App.Healthcheck,
		Env:            ro,
	}
}

// edgeReplicaInputs resolves the shared inputs (replica spec + RO
// container spec) for an app, or ok=false when the app isn't eligible.
// replicaURL is meta-authoritative like startReplica — the managed
// bucket URL may be injected at deploy when config left it unset.
func (d *Daemon) edgeReplicaInputs(orgID, appName string, meta AppMeta, cfg *config.Config, buildDir, releaseID string) (ReplicaSpec, ContainerSpec, int, bool) {
	// Promoted metas are writers (ADR-016) — never re-enter RO replica
	// mode against a node's own primary DB.
	if meta.Promoted || meta.Demoted {
		return ReplicaSpec{}, ContainerSpec{}, 0, false
	}
	if !edgeReadsEnabled() || !meta.ReadReplicas {
		return ReplicaSpec{}, ContainerSpec{}, 0, false
	}
	replicaURL := meta.ReplicaURL
	if replicaURL == "" {
		replicaURL = cfg.Storage.ReplicaURL
	}
	sqlitePath := meta.SQLitePath
	if sqlitePath == "" {
		sqlitePath = cfg.Storage.SQLitePath
	}
	if replicaURL == "" || sqlitePath == "" || strings.TrimSpace(meta.AppDir) == "" && strings.TrimSpace(buildDir) == "" {
		return ReplicaSpec{}, ContainerSpec{}, 0, false
	}
	dbPath := d.resolveHostSQLitePath(orgID, appName, sqlitePath)
	if _, err := d.secureSQLiteHostPath(orgID, appName, dbPath); err != nil {
		return ReplicaSpec{}, ContainerSpec{}, 0, false
	}
	safeURL, err := d.secureReplicaURL(orgID, appName, replicaURL)
	if err != nil {
		return ReplicaSpec{}, ContainerSpec{}, 0, false
	}
	access, secret := d.managedCredsFor(orgID, appName, safeURL)
	spec := ReplicaSpec{
		DBPath:     dbPath,
		ReplicaURL: safeURL,
		SyncMs:     meta.SyncMs,
		AccessKey:  access,
		SecretKey:  secret,
	}
	dir := buildDir
	if dir == "" {
		dir = meta.AppDir
	}
	port := d.allocatePort(d.seq)
	// Host path for the restored DB — mirror under edge/<org>/<app> so
	// the container sees it at its configured sqlite_path.
	hostDB := filepath.Join(d.storage.ReplicaDir(), "edge", orgID, appName, filepath.Base(strings.TrimSpace(sqlitePath)))
	var ctr ContainerSpec
	if cfg == nil {
		// restartEdgeReplica path: rebuild cfg-shaped fields from meta.
		ctr = ContainerSpec{
			OrgID: orgID, AppName: appName, ReleaseID: releaseID + "-ro",
			AppDir: dir, Port: port,
			CPUMillicores: meta.CPUMillicores, MemoryMB: meta.MemoryMB,
			SQLitePath: sqlitePath, SQLiteHostPath: hostDB, SQLiteReadOnly: true,
			Healthcheck: meta.Healthcheck,
			Env:         d.containerEnv(orgID, appName, meta.Env),
		}
		ro := make(map[string]string, len(ctr.Env)+1)
		for k, v := range ctr.Env {
			ro[k] = v
		}
		ro["SC_READ_REPLICA"] = "1"
		ctr.Env = ro
	} else {
		ctr = d.edgeReplicaContainerSpec(cfg, dir, releaseID, "", port)
		ctr.SQLiteHostPath = hostDB
	}
	return spec, ctr, port, true
}

// maybeStartEdgeReplica launches (or replaces) the edge replica after a
// deploy. Declared states are audited, never deploy failures.
func (d *Daemon) maybeStartEdgeReplica(cfg *config.Config, buildDir, releaseID string) {
	s := d.edgeReplicas()
	if s == nil {
		return
	}
	key := tenantKey(cfg.App.OrgID, cfg.App.Name)
	meta := AppMeta{
		OrgID: cfg.App.OrgID, AppName: cfg.App.Name,
		SQLitePath: cfg.Storage.SQLitePath, ReplicaURL: cfg.Storage.ReplicaURL,
		SyncMs: cfg.Storage.SyncMs, ReadReplicas: cfg.Storage.ReadReplicas,
		AppDir: buildDir,
	}
	// meta.ReplicaURL may carry the managed URL — prefer persisted meta.
	d.metaMu.RLock()
	if m, ok := d.appMeta[key]; ok {
		if m.ReplicaURL != "" {
			meta.ReplicaURL = m.ReplicaURL
		}
		if m.SyncMs != 0 {
			meta.SyncMs = m.SyncMs
		}
	}
	d.metaMu.RUnlock()
	spec, ctr, port, ok := d.edgeReplicaInputs(cfg.App.OrgID, cfg.App.Name, meta, cfg, buildDir, releaseID)
	if !ok {
		// Opted out or ineligible — make sure no stale replica lingers.
		s.Remove(key)
		return
	}
	st := s.Start(key, cfg.App.OrgID, cfg.App.Name, spec, ctr, port, d.Runtime())
	if st.State == "missing_binary" || st.State == "error" {
		d.audit.Record(AuditEvent{Type: "edge_replica_degraded", OrgID: cfg.App.OrgID,
			AppName: cfg.App.Name, Detail: st.State + ": " + st.LastError})
	}
}

// --- traffic split (P2) -------------------------------------------------

// edgeReplicaReadUpstream reports the replica upstream when it is
// eligible to serve GET/HEAD reads: state serving, container up, and
// freshness lag within the app's bound (storage.read_replica_max_lag_s,
// default 30s). Anything else falls back to the primary — the lag
// guard is the daemon's decision, Caddy only renders what it's given.
func (d *Daemon) edgeReplicaReadUpstream(orgID, appName string) (string, bool) {
	st := d.edgeReplicaStatus(tenantKey(orgID, appName))
	if st == nil || st.State != "serving" || st.Upstream == "" {
		return "", false
	}
	maxLag := 30.0
	d.metaMu.RLock()
	if m, ok := d.appMeta[tenantKey(orgID, appName)]; ok && m.ReadReplicaMaxLagS > 0 {
		maxLag = float64(m.ReadReplicaMaxLagS)
	}
	d.metaMu.RUnlock()
	if st.LagSeconds > maxLag {
		return "", false
	}
	return st.Upstream, true
}

// edgeReplicaRouteSignature renders the current read-routing decision
// for every replica-enabled app; the guard loop reapplies Caddy only
// when this signature changes.
func (d *Daemon) edgeReplicaRouteSignature() string {
	d.metaMu.RLock()
	type ent struct{ org, app string }
	var apps []ent
	for _, m := range d.appMeta {
		if m.ReadReplicas {
			apps = append(apps, ent{m.OrgID, m.AppName})
		}
	}
	d.metaMu.RUnlock()
	sort.Slice(apps, func(i, j int) bool {
		if apps[i].org != apps[j].org {
			return apps[i].org < apps[j].org
		}
		return apps[i].app < apps[j].app
	})
	var b strings.Builder
	for _, a := range apps {
		up, ok := d.edgeReplicaReadUpstream(a.org, a.app)
		fmt.Fprintf(&b, "%s/%s=%s:%t;", a.org, a.app, up, ok)
	}
	return b.String()
}

// startEdgeReplicaGuard launches the lag-guard re-render loop once.
// Lag drifts continuously, so eligibility is re-evaluated on a tick and
// the route table is only reapplied when the decision set changes.
func (d *Daemon) startEdgeReplicaGuard() {
	d.edgeGuardOnce.Do(func() {
		go func() {
			t := time.NewTicker(5 * time.Second)
			defer t.Stop()
			for range t.C {
				d.refreshEdgeReplicaRoutes()
			}
		}()
	})
}

func (d *Daemon) refreshEdgeReplicaRoutes() {
	sig := d.edgeReplicaRouteSignature()
	d.edgeGuardMu.Lock()
	changed := sig != d.edgeRouteSig
	if changed {
		d.edgeRouteSig = sig
	}
	d.edgeGuardMu.Unlock()
	if changed {
		if err := d.router.Reapply(); err != nil {
			d.audit.Record(AuditEvent{Type: "caddy_apply_failed", Detail: "edge replica lag guard: " + err.Error()})
		}
	}
}

// restartEdgeReplica relaunches the replica from persisted meta — used
// by boot reconcile so a daemon restart restores the RO instance.
func (d *Daemon) restartEdgeReplica(orgID, appName string, meta AppMeta, releaseID string) {
	s := d.edgeReplicas()
	if s == nil {
		return
	}
	spec, ctr, port, ok := d.edgeReplicaInputs(orgID, appName, meta, nil, "", releaseID)
	if !ok {
		return
	}
	st := s.Start(tenantKey(orgID, appName), orgID, appName, spec, ctr, port, d.Runtime())
	if st.State == "missing_binary" || st.State == "error" {
		d.audit.Record(AuditEvent{Type: "edge_replica_degraded", OrgID: orgID,
			AppName: appName, Detail: st.State + ": " + st.LastError})
	}
}
