package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/creova-gif/smallcloud/pkg/config"
	"github.com/creova-gif/smallcloud/pkg/detect"
)

// ErrReleaseExists signals an idempotent-deploy conflict: the release_id is
// already taken by a deployment with different inputs.
var ErrReleaseExists = errors.New("release_id already deployed")

// ErrDockerfileMissing: runtime=dockerfile was configured but the build
// context has no Dockerfile (EXP-C — set runtime=auto or add one).
var ErrDockerfileMissing = errors.New("runtime is dockerfile but no Dockerfile exists in the build context")

type AppMeta struct {
	OrgID         string            `json:"org_id"`
	AppName       string            `json:"app_name"`
	Domain        string            `json:"domain"`
	Healthcheck   string            `json:"healthcheck"`
	SQLitePath    string            `json:"sqlite_path"`
	AppDir        string            `json:"app_dir,omitempty"`
	CPUMillicores int               `json:"cpu_millicores,omitempty"`
	MemoryMB      int               `json:"memory_mb,omitempty"`
	Env           map[string]string `json:"env,omitempty"`
	SourceRef     string            `json:"source_ref,omitempty"`
	Visibility    string            `json:"visibility,omitempty"`
	ShareHashes   []string          `json:"share_hashes,omitempty"`
	Preview       *PreviewMeta      `json:"preview,omitempty"`
	ReplicaURL    string            `json:"replica_url,omitempty"`
	SyncMs        int               `json:"sync_ms,omitempty"`
	ReadReplicas  bool              `json:"read_replicas,omitempty"`
	// ReadReplicaMaxLagS bounds replica freshness for GET/HEAD routing
	// (edge read replicas P2); 0 = default 30s.
	ReadReplicaMaxLagS int `json:"read_replica_max_lag_s,omitempty"`
	// CommitSHA is the gitops head SHA for push-deployed apps — the
	// fetchable ref edge replicas (P3a) use to rebuild identical source.
	CommitSHA string `json:"commit_sha,omitempty"`
	// Shadow marks a CP-assigned read replica (ADR-014): routeless RO
	// twin hosted on this daemon for another node's app. Never owns a
	// route, budget entry, or domain.
	Shadow bool `json:"shadow,omitempty"`
	// Repo is the gitops source ref (owner/repo) — persisted on shadow
	// metas so a promoted node can advertise a fetchable want (P3b).
	Repo string `json:"repo,omitempty"`
	// Promoted marks a former shadow that accepted the P3b fence and
	// flipped to writer (ADR-016): RO container stopped, app container
	// RW on the restored DB, litestream replicate on the same
	// replica_url. PromoteFence binds the flip to the CP-issued token.
	Promoted     bool   `json:"promoted,omitempty"`
	PromoteFence string `json:"promote_fence,omitempty"`
	// PromotedDBPath is the host path of the restored DB a promoted
	// node writes — it lives under the edge replica root, not the
	// primary resolveHostSQLitePath location.
	PromotedDBPath string `json:"promoted_db_path,omitempty"`
	// Demoted marks a previous primary fenced by CP (ADR-016): writes
	// are fenced off permanently until a fresh deploy or failback —
	// reconcile never restarts its container or replicate child.
	Demoted     bool   `json:"demoted,omitempty"`
	DemoteFence string `json:"demote_fence,omitempty"`
	// SteerAddr is the promoted writer's proxy address this node
	// advertises once promoted (ADR-017) — reported on replica wants
	// so CP can steer the demoted node's domain here.
	SteerAddr string `json:"steer_addr,omitempty"`
	// MaxMonthlyUSD/AlertAtPct carry the deploy-time budget cap so a
	// promoted node (ADR-016) can re-register the same hard stop —
	// the budget tracker is per-daemon and shadows never had one.
	MaxMonthlyUSD float64 `json:"max_monthly_usd,omitempty"`
	AlertAtPct    float64 `json:"alert_at_pct,omitempty"`
	// LastDrill is the most recent failover-drill receipt (EXP-E) —
	// persisted so the measured RPO survives restarts and surfaces in
	// status/console (MOAT-TRUST-04).
	LastDrill *DrillReceipt `json:"last_drill,omitempty"`
	// DrillHistory is the bounded receipt log (newest first, capped at
	// drillHistoryLimit) — the published drill history behind TRUST-04's
	// scheduled-drill milestone. LastDrill is always history[0]'s twin.
	DrillHistory []DrillReceipt `json:"drill_history,omitempty"`
	// Releases snapshots the container spec per release ID so restarting
	// an older release (standby/rollback/recovery) uses the config it
	// was deployed with, not whatever the newest deploy changed.
	Releases map[string]AppMeta `json:"releases,omitempty"`
}

type AppStatus struct {
	OrgID         string             `json:"org_id"`
	AppName       string             `json:"app_name"`
	Route         RouteEntry         `json:"route"`
	Budget        AppBudgetState     `json:"budget"`
	LastSnapshot  *SnapshotMetadata  `json:"last_snapshot,omitempty"`
	MeteringStale bool               `json:"metering_stale,omitempty"`
	Litestream    *ReplicaStatus     `json:"litestream,omitempty"`
	EdgeReplica   *EdgeReplicaStatus `json:"edge_replica,omitempty"`
	Usage         *AppUsage          `json:"usage,omitempty"`
	Visibility    string             `json:"visibility,omitempty"`
	SourceRef     string             `json:"source_ref,omitempty"`
	Shadow        bool               `json:"shadow,omitempty"`
	Promoted      bool               `json:"promoted,omitempty"`
	Demoted       bool               `json:"demoted,omitempty"`
	LastDrill     *DrillReceipt      `json:"last_drill,omitempty"`
	DrillHistory  []DrillReceipt     `json:"drill_history,omitempty"`
}

// AppUsage is the since-boot request/egress counter diagnostic surfaced
// alongside budget state (EXP-G2). Billing truth stays AppBudgetState.
type AppUsage struct {
	Requests int64 `json:"requests"`
	BytesOut int64 `json:"bytes_out"`
	Errors   int64 `json:"errors"` // 5xx responses since boot
}

type DaemonState struct {
	Seq           int                          `json:"seq"`
	Budgets       map[string]*AppBudgetState   `json:"budgets"`
	OrgQuotas     map[string]float64           `json:"org_quotas,omitempty"`
	Routes        map[string]*RouteEntry       `json:"routes"`
	Generations   map[string]int               `json:"generations"`
	Snapshots     map[string]*SnapshotMetadata `json:"snapshots"`
	AppMeta       map[string]AppMeta           `json:"app_meta"`
	AuditEvents   []AuditEvent                 `json:"audit_events,omitempty"`
	WorkerNodes   []WorkerNode                 `json:"worker_nodes,omitempty"`
	Bindings      map[string]RepoBinding       `json:"bindings,omitempty"`
	Installations map[string]AppInstallation   `json:"installations,omitempty"`
	Tokens        map[string]TokenRecord       `json:"tokens,omitempty"`
	CloudLink     *CloudLink                   `json:"cloud_link,omitempty"`
	Alerts        map[string]*AlertRule        `json:"alerts,omitempty"`
	AlertChannels map[string]AlertChannel      `json:"alert_channels,omitempty"`
}

type DeploymentResult struct {
	OrgID        string            `json:"org_id"`
	AppName      string            `json:"app_name"`
	ReleaseID    string            `json:"release_id"`
	ActiveColor  ReleaseColor      `json:"active_color"`
	Upstream     string            `json:"upstream"`
	DeployTimeMs int64             `json:"deploy_time_ms"`
	ColdStartMs  int64             `json:"cold_start_ms"`
	Route        RouteEntry        `json:"route"`
	Cgroup       *CgroupLimits     `json:"cgroup"`
	Budget       AppBudgetState    `json:"budget"`
	LastSnapshot *SnapshotMetadata `json:"last_snapshot,omitempty"`
	Idempotent   bool              `json:"idempotent,omitempty"`
}

type Daemon struct {
	mu             sync.Mutex
	metaMu         sync.RWMutex
	tenantLocks    sync.Map
	previewLocks   sync.Map
	portMu         sync.Mutex
	reservedPorts  map[int]bool
	budget         *BudgetTracker
	cgroups        *CgroupManager
	storage        *StorageManager
	router         *CaddyRouter
	runtime        ContainerRuntime
	stateKey       []byte
	notifier       *WebhookNotifier
	audit          *AuditLog
	pool           *WorkerPool
	seq            int
	appMeta        map[string]AppMeta
	snapshots      map[string]*SnapshotMetadata
	stateDir       atomic.Pointer[string]
	stateMtime     time.Time
	sources        *SourceStore
	meterCfg       atomic.Pointer[MeteringConfig]
	meterMu        sync.Mutex
	meterFlushMu   sync.Mutex
	meterLedger    map[string]*meterLedger
	lastMeterTick  atomic.Int64
	accessLogSrc   atomic.Pointer[accessLogSource]
	fetcher        SourceFetcher
	poster         StatusPoster
	commenter      PRCommenter
	bindingsMu     sync.RWMutex
	bindings       map[string]RepoBinding
	instMu         sync.Mutex
	installations  map[string]AppInstallation
	appMu          sync.Mutex
	appMinterInit  bool
	appMinterCache *githubAppMinter
	gitTokMu       sync.Mutex
	gitTokCache    map[string]gitTokenCacheEntry
	deliveriesMu   sync.Mutex
	deliveries     map[string]time.Time
	gitopsSem      chan struct{}
	exportCount    atomic.Uint64
	drillCount     atomic.Uint64
	drillFailCount atomic.Uint64
	litestream     atomic.Pointer[LitestreamSupervisor]
	tokensMu       sync.RWMutex
	tokens         map[string]TokenRecord
	cloudMu        sync.Mutex
	cloudLink      *CloudLink
	alerts         *AlertEngine
	alertChannels  *alertChannelStore
	serveCtx       context.Context
	mcpHandler     atomic.Pointer[http.Handler]
	tunnelRunning  atomic.Bool
	tunnelCancel   atomic.Pointer[context.CancelFunc]
	egress         atomic.Pointer[egressConfig]
	edgeReps       atomic.Pointer[EdgeReplicaSupervisor]
	edgeGuardOnce  sync.Once
	edgeGuardMu    sync.Mutex
	edgeRouteSig   string
	promoteAudit   promoteAuditDedup
}

// egressConfig is the daemon-level EdgeGate wiring (SMALLCLOUD_EGRESS=
// edgegate). Workloads reach EdgeGate's listener with X-EdgeGate-Token;
// upstream secrets stay inside EdgeGate's secret store — apps hold none.
type egressConfig struct {
	addr  string // EdgeGate base URL, e.g. http://edgegate.internal:8080
	token string // X-EdgeGate-Token workload credential
}

// SetEgress enables EdgeGate egress injection for subsequently (re)started
// containers. Call before serving; addr and token are required non-empty.
func (d *Daemon) SetEgress(addr, token string) {
	d.egress.Store(&egressConfig{addr: addr, token: token})
}

// containerEnv merges daemon-level egress wiring into the runtime env.
// Injection is all-or-nothing: if the app sets ANY SMALLCLOUD_EGRESS_*
// var, the daemon injects none — a partial override would pair a
// user-chosen URL with the daemon's workload token and leak the
// EdgeGate credential to an attacker host. Egress vars are injected at
// container start only and never persisted into AppMeta.Env, keeping the
// workload token out of state.json.
func (d *Daemon) containerEnv(orgID, appName string, env map[string]string) map[string]string {
	eg := d.egress.Load()
	if eg == nil {
		return env
	}
	for k := range env {
		if strings.HasPrefix(k, "SMALLCLOUD_EGRESS_") {
			return env
		}
	}
	out := make(map[string]string, len(env)+5)
	for k, v := range env {
		out[k] = v
	}
	out["SMALLCLOUD_EGRESS_URL"] = eg.addr
	out["SMALLCLOUD_EGRESS_TOKEN"] = eg.token
	out["SMALLCLOUD_EGRESS_AUTH_HEADER"] = "X-EdgeGate-Token"
	out["SMALLCLOUD_EGRESS_ORG"] = orgID
	out["SMALLCLOUD_EGRESS_WORKLOAD"] = appName
	return out
}

// SetStateDir binds the daemon's state dir: where state.json, the builds
// artifact tree, and route-table snapshots live. Called by serve mode and any
// remote-facing path before handlers run.
func (d *Daemon) SetStateDir(dir string, maxUploadBytes int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stateDir.Store(&dir)
	d.sources = NewSourceStore(filepath.Join(dir, "builds"), maxUploadBytes)
	d.litestream.Store(NewLitestreamSupervisor(dir, func(e AuditEvent) { d.audit.Record(e) }))
	d.edgeReps.Store(NewEdgeReplicaSupervisor(dir, d.storage.ReplicaDir(),
		func(e AuditEvent) { d.audit.Record(e) }, d.releasePort))
	d.startEdgeReplicaGuard()
}

// Sources returns the content-addressed source store, or nil until
// SetStateDir runs.
func (d *Daemon) Sources() *SourceStore {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sources
}

// persistNow snapshots state to disk after a mutation so a crash can't
// restore stale appMeta/routes — a stale table derived into /load would wipe
// every route (D15a). Must never be called while d.mu is held; SaveState
// takes it.
func (d *Daemon) persistNow() {
	dir := d.stateDir.Load()
	if dir == nil {
		return
	}
	if err := d.SaveState(filepath.Join(*dir, "state.json")); err != nil {
		d.audit.Record(AuditEvent{Type: "state_persist_failed", Detail: err.Error()})
	}
}

// EnableRequestMetering registers the Caddy access-log usage source and
// points route rendering at dir so site blocks emit per-site JSON logs
// (EXP-G2). Reapply makes existing routes start logging immediately.
func (d *Daemon) EnableRequestMetering(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("access log dir required")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	d.accessLogSrc.Store(newAccessLogSource(dir))
	d.router.SetAccessLogDir(dir)
	return d.router.Reapply()
}

// usageFor returns the since-boot request/egress counters for an app.
func (d *Daemon) usageFor(orgID, appName string) *AppUsage {
	d.meterMu.Lock()
	defer d.meterMu.Unlock()
	l, ok := d.meterLedger[tenantKey(orgID, appName)]
	if !ok || (l.requests == 0 && l.bytesOut == 0 && l.errors == 0) {
		return nil
	}
	return &AppUsage{Requests: l.requests, BytesOut: l.bytesOut, Errors: l.errors}
}

// replicas returns the litestream supervisor, or nil until SetStateDir runs.
func (d *Daemon) replicas() *LitestreamSupervisor {
	return d.litestream.Load()
}

func (d *Daemon) replicaStatus(key string) *ReplicaStatus {
	if r := d.replicas(); r != nil {
		return r.Status(key)
	}
	return nil
}

// startReplica (re)launches litestream for the app after a deploy. Missing
// binary or empty replica_url are declared states — never deploy failures.
func (d *Daemon) startReplica(cfg *config.Config) {
	r := d.replicas()
	if r == nil {
		return
	}
	key := tenantKey(cfg.App.OrgID, cfg.App.Name)
	dbPath := d.resolveHostSQLitePath(cfg.App.OrgID, cfg.App.Name, cfg.Storage.SQLitePath)
	if _, err := d.secureSQLiteHostPath(cfg.App.OrgID, cfg.App.Name, dbPath); err != nil {
		d.audit.Record(AuditEvent{Type: "litestream_degraded", OrgID: cfg.App.OrgID,
			AppName: cfg.App.Name, Detail: "sqlite path rejected: " + err.Error()})
		return
	}
	// The meta's ReplicaURL is authoritative — it may carry the managed
	// bucket URL injected at deploy when config left it unset.
	d.metaMu.RLock()
	meta, hasMeta := d.appMeta[key]
	d.metaMu.RUnlock()
	replicaURL := cfg.Storage.ReplicaURL
	if hasMeta && meta.ReplicaURL != "" {
		replicaURL = meta.ReplicaURL
	}
	var access, secret string
	access, secret = d.managedCredsFor(cfg.App.OrgID, cfg.App.Name, replicaURL)
	safeURL, err := d.secureReplicaURL(cfg.App.OrgID, cfg.App.Name, replicaURL)
	if err != nil {
		d.audit.Record(AuditEvent{Type: "litestream_degraded", OrgID: cfg.App.OrgID,
			AppName: cfg.App.Name, Detail: "replica url rejected: " + err.Error()})
		return
	}
	replicaURL = safeURL
	st := r.Start(key, ReplicaSpec{
		DBPath:     dbPath,
		ReplicaURL: replicaURL,
		SyncMs:     cfg.Storage.SyncMs,
		AccessKey:  access,
		SecretKey:  secret,
	})
	if st.State == "missing_binary" || st.State == "backoff" {
		d.audit.Record(AuditEvent{Type: "litestream_degraded", OrgID: cfg.App.OrgID,
			AppName: cfg.App.Name, Detail: st.State + ": " + st.LastError})
	}
}

// stopReplica halts replication on app delete.
func (d *Daemon) stopReplica(orgID, appName string) {
	if r := d.replicas(); r != nil {
		r.Remove(tenantKey(orgID, appName))
	}
}

// restartReplica relaunches litestream for an app from its persisted meta —
// used by RestoreSnapshot once the DB file has been replaced.
func (d *Daemon) restartReplica(orgID, appName string, meta AppMeta, dbPath string) {
	r := d.replicas()
	if r == nil || meta.ReplicaURL == "" {
		return
	}
	access, secret := d.managedCredsFor(orgID, appName, meta.ReplicaURL)
	safeURL, err := d.secureReplicaURL(orgID, appName, meta.ReplicaURL)
	if err != nil {
		d.audit.Record(AuditEvent{Type: "litestream_degraded", OrgID: orgID,
			AppName: appName, Detail: "replica url rejected: " + err.Error()})
		return
	}
	r.Start(tenantKey(orgID, appName), ReplicaSpec{
		DBPath:     dbPath,
		ReplicaURL: safeURL,
		SyncMs:     meta.SyncMs,
		AccessKey:  access,
		SecretKey:  secret,
	})
}

// previewSourceRefs returns the staged source refs of live preview apps
// belonging to parentApp — their trees share the parent's source namespace
// and must survive GC alongside the parent's own refs.
func (d *Daemon) previewSourceRefs(orgID, parentApp string) []string {
	d.metaMu.RLock()
	defer d.metaMu.RUnlock()
	var refs []string
	for _, m := range d.appMeta {
		if m.OrgID == orgID && m.Preview != nil && m.Preview.ParentApp == parentApp && m.SourceRef != "" {
			refs = append(refs, m.SourceRef)
		}
	}
	return refs
}

// ReconcileReplicas restarts replication for persisted metas after LoadState
// (boot path, next to ReconcileContainers).
func (d *Daemon) ReconcileReplicas() {
	r := d.replicas()
	if r == nil {
		return
	}
	d.metaMu.RLock()
	metas := make([]AppMeta, 0, len(d.appMeta))
	for _, m := range d.appMeta {
		metas = append(metas, m)
	}
	d.metaMu.RUnlock()
	for _, m := range metas {
		// Shadows are restore-only (ADR-014): a replicate child here
		// would be a second writer to the primary's replica prefix —
		// stale generations could be pushed back and served by the
		// restore loop. Demoted metas keep ReplicaURL for forensics
		// but must never restart a writer either (ADR-016).
		if m.ReplicaURL == "" || m.Demoted || m.Shadow {
			continue
		}
		dbPath := m.PromotedDBPath
		var pathErr error
		if dbPath == "" {
			dbPath = d.resolveHostSQLitePath(m.OrgID, m.AppName, m.SQLitePath)
			_, pathErr = d.secureSQLiteHostPath(m.OrgID, m.AppName, dbPath)
		} else {
			_, pathErr = d.securePromotedDBPath(m.OrgID, m.AppName, dbPath)
		}
		if pathErr != nil {
			d.audit.Record(AuditEvent{Type: "litestream_degraded", OrgID: m.OrgID,
				AppName: m.AppName, Detail: "sqlite path rejected: " + pathErr.Error()})
			continue
		}
		safeURL, err := d.secureReplicaURL(m.OrgID, m.AppName, m.ReplicaURL)
		if err != nil {
			d.audit.Record(AuditEvent{Type: "litestream_degraded", OrgID: m.OrgID,
				AppName: m.AppName, Detail: "replica url rejected: " + err.Error()})
			continue
		}
		access, secret := d.managedCredsFor(m.OrgID, m.AppName, m.ReplicaURL)
		r.Start(tenantKey(m.OrgID, m.AppName), ReplicaSpec{
			DBPath:     dbPath,
			ReplicaURL: safeURL,
			SyncMs:     m.SyncMs,
			AccessKey:  access,
			SecretKey:  secret,
		})
	}
}

// ShutdownLitestream stops all replica children (daemon stop path).
func (d *Daemon) ShutdownLitestream() {
	if r := d.replicas(); r != nil {
		r.Shutdown()
	}
	if s := d.edgeReplicas(); s != nil {
		s.Shutdown()
	}
}

// Drill performs a failover drill (EXP-E): stop the live container, measure
// the newest replica's lag vs. the stop time, restart, and emit a receipt —
// the measured proof behind the "<1s RPO" claim. No replica → ErrNoReplica,
// not a fabricated receipt.
func (d *Daemon) Drill(ctx context.Context, orgID, appName string) (*DrillReceipt, error) {
	return d.runDrill(ctx, orgID, appName, "manual")
}

// runDrill wraps drill() with failure accounting + audit — every failed
// drill (manual or scheduled) is counted and audited, not silently dropped.
func (d *Daemon) runDrill(ctx context.Context, orgID, appName, trigger string) (*DrillReceipt, error) {
	rec, err := d.drill(ctx, orgID, appName, trigger)
	if err != nil {
		d.drillFailCount.Add(1)
		d.audit.Record(AuditEvent{
			Type: "litestream_drill_failed", OrgID: orgID, AppName: appName,
			Detail: "trigger=" + trigger + " error=" + err.Error(),
		})
	}
	return rec, err
}

func (d *Daemon) drill(ctx context.Context, orgID, appName, trigger string) (*DrillReceipt, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return nil, err
	}
	d.metaMu.RLock()
	meta, ok := d.appMeta[tenantKey(orgID, appName)]
	d.metaMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w for %s/%s", ErrNoRouteFound, orgID, appName)
	}
	if meta.ReplicaURL == "" {
		return nil, ErrNoReplica
	}
	route, ok := d.router.GetRoute(orgID, appName)
	if !ok {
		return nil, fmt.Errorf("%w for %s/%s", ErrNoRouteFound, orgID, appName)
	}

	stoppedAt := time.Now().UTC()
	rt := d.Runtime()
	// A drill must take down every running replica — stopping only the
	// active release understates the real RPO (standby still serves).
	for _, rel := range []string{route.ActiveReleaseID, route.StandbyReleaseID} {
		if rel == "" {
			continue
		}
		if err := rt.Stop(ctx, orgID, appName, rel); err != nil {
			return nil, fmt.Errorf("stop release %s: %w", rel, err)
		}
	}

	receipt := &DrillReceipt{
		OrgID: orgID, AppName: appName, DrillAt: stoppedAt.Format(time.RFC3339),
		StoppedAt: stoppedAt.Format(time.RFC3339),
	}

	snaps, err := d.storage.ListSnapshots(orgID, appName)
	if err == nil && len(snaps) > 0 {
		lag := stoppedAt.Sub(snaps[0].SyncedAt)
		receipt.ReplicaLagMs = lag.Milliseconds()
		receipt.RPOBoundMs = receipt.ReplicaLagMs
		receipt.RestoreDir = d.storage.ReplicaDir()
	} else {
		receipt.Detail = "no local snapshots found; lag unmeasurable"
		receipt.RPOBoundMs = -1
	}

	if _, err := d.ensureReleaseRunning(ctx, route, route.ActiveReleaseID, route.ActiveUpstream); err != nil {
		receipt.RestoredRunning = false
		receipt.Detail += " restart failed: " + err.Error()
	} else {
		receipt.RestoredRunning = true
		// The drill stopped the standby too — leaving it down silently
		// halves redundancy while the route still points at it.
		if route.StandbyReleaseID != "" {
			_, _ = d.ensureReleaseRunning(ctx, route, route.StandbyReleaseID, route.StandbyUpstream)
		}
	}

	d.audit.Record(AuditEvent{
		Type: "litestream_drill", OrgID: orgID, AppName: appName,
		Detail: fmt.Sprintf("trigger=%s rpo_bound_ms=%d lag_ms=%d restored=%v",
			trigger, receipt.RPOBoundMs, receipt.ReplicaLagMs, receipt.RestoredRunning),
	})
	// Persist the receipt on the app meta so the measured RPO is
	// visible in /v1/status and survives restarts — the audit event
	// alone is a log line, not a queryable claim. The bounded history
	// is the published receipt log (TRUST-04 scheduled drills).
	d.metaMu.Lock()
	if m, ok := d.appMeta[tenantKey(orgID, appName)]; ok {
		m.LastDrill = receipt
		m.DrillHistory = appendDrillHistory(m.DrillHistory, *receipt)
		d.appMeta[tenantKey(orgID, appName)] = m
	}
	d.metaMu.Unlock()
	d.persistNow()
	d.drillCount.Add(1)
	return receipt, nil
}

// RestoreSnapshot overwrites the app's live SQLite file with the latest
// verified litestream replica, then restarts the containers so they
// reopen the restored DB. Explicit and audited — the console gates it
// behind a confirm dialog (restore is a confirmed action, Paper 13).
func (d *Daemon) RestoreSnapshot(ctx context.Context, orgID, appName string) (*SnapshotMetadata, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return nil, err
	}
	// Serialize against deploy/rollback/delete — a concurrent deploy
	// must not write to the DB inode the restore is about to replace.
	unlock := d.lockTenant(orgID, appName)
	defer unlock()
	d.metaMu.RLock()
	meta, ok := d.appMeta[tenantKey(orgID, appName)]
	d.metaMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w for %s/%s", ErrNoRouteFound, orgID, appName)
	}
	if meta.SQLitePath == "" {
		return nil, fmt.Errorf("app %s/%s has no sqlite storage", orgID, appName)
	}
	if !d.storage.HasReplica(orgID, appName) {
		return nil, fmt.Errorf("no replica snapshot for %s/%s", orgID, appName)
	}
	route, ok := d.router.GetRoute(orgID, appName)
	if !ok {
		return nil, fmt.Errorf("%w for %s/%s", ErrNoRouteFound, orgID, appName)
	}

	rt := d.Runtime()
	// Stop live containers before overwriting the DB file — a running
	// process holding the old inode would keep writing to unlinked data.
	for _, rel := range []string{route.ActiveReleaseID, route.StandbyReleaseID} {
		if rel == "" {
			continue
		}
		if err := rt.Stop(ctx, orgID, appName, rel); err != nil {
			return nil, fmt.Errorf("stop release %s before restore: %w", rel, err)
		}
	}

	resolved := d.resolveHostSQLitePath(orgID, appName, meta.SQLitePath)
	if _, err := d.secureSQLiteHostPath(orgID, appName, resolved); err != nil {
		return nil, err
	}
	// Quiesce replication before overwriting the DB — litestream holds
	// the file open and would replay/ship stale WAL frames mid-restore.
	d.stopReplica(orgID, appName)
	snap, err := d.storage.Restore(orgID, appName, resolved)
	if err != nil {
		// Restore is atomic (stage+rename) — the live file is untouched on
		// failure, so bring the app back up on the old data.
		_, _ = d.ensureReleaseRunning(ctx, route, route.ActiveReleaseID, route.ActiveUpstream)
		d.restartReplica(orgID, appName, meta, resolved)
		return nil, err
	}
	// The replica's -wal/-shm sidecars belong to the pre-restore database;
	// leaving them lets stale frames replay over the restored snapshot.
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(resolved + suffix)
	}
	d.recordSnapshot(orgID, appName, snap)

	if _, err := d.ensureReleaseRunning(ctx, route, route.ActiveReleaseID, route.ActiveUpstream); err != nil {
		d.audit.Record(AuditEvent{Type: "snapshot_restore_failed", OrgID: orgID,
			AppName: appName, Detail: "restart failed: " + err.Error()})
		return snap, fmt.Errorf("snapshot restored but restart failed: %w", err)
	}
	if route.StandbyReleaseID != "" {
		_, _ = d.ensureReleaseRunning(ctx, route, route.StandbyReleaseID, route.StandbyUpstream)
	}
	d.restartReplica(orgID, appName, meta, resolved)

	d.audit.Record(AuditEvent{Type: "snapshot_restored", OrgID: orgID, AppName: appName,
		Detail: fmt.Sprintf("sha256=%s size_bytes=%d generation=%d", snap.SHA256, snap.SizeBytes, snap.Generation)})
	return snap, nil
}

// AppEnv returns the app's persisted env map (copy) for local/CLI callers —
// the same data GET /v1/apps/{o}/{a}/env names and the reveal endpoint
// returns. Values may be sealed at rest; callers must not log them.
func (d *Daemon) AppEnv(orgID, appName string) (map[string]string, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return nil, err
	}
	key := tenantKey(orgID, appName)
	d.metaMu.RLock()
	meta, ok := d.appMeta[key]
	d.metaMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("app %s/%s not found", orgID, appName)
	}
	out := make(map[string]string, len(meta.Env))
	for k, v := range meta.Env {
		out[k] = v
	}
	return out, nil
}

// UpdateAppEnv merges set keys and removes unset keys on an app's persisted
// env, then restarts running containers so the new environment takes effect.
// Values are never logged — the audit event records key names only.
func (d *Daemon) UpdateAppEnv(ctx context.Context, orgID, appName string, set map[string]string, unset []string) ([]string, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return nil, err
	}
	if len(set) == 0 && len(unset) == 0 {
		return nil, errors.New("nothing to update: provide env or unset")
	}
	// Same rules as smallcloud.toml — the API must not become a bypass
	// for the unsafe-key blocklist (LD_PRELOAD et al).
	if err := config.ValidateEnvEntries(set); err != nil {
		return nil, err
	}
	key := tenantKey(orgID, appName)
	d.metaMu.Lock()
	meta, ok := d.appMeta[key]
	if !ok {
		d.metaMu.Unlock()
		return nil, fmt.Errorf("app %s/%s not found", orgID, appName)
	}
	newEnv := make(map[string]string, len(meta.Env)+len(set))
	for k, v := range meta.Env {
		newEnv[k] = v
	}
	changed := make([]string, 0, len(set)+len(unset))
	for k := range set {
		if _, existed := newEnv[k]; !existed {
			changed = append(changed, "+"+k)
		} else {
			changed = append(changed, "~"+k)
		}
		newEnv[k] = set[k]
	}
	for _, k := range unset {
		if _, existed := newEnv[k]; existed {
			changed = append(changed, "-"+k)
			delete(newEnv, k)
		}
	}
	meta.Env = newEnv
	// Env updates apply to every release snapshot too — restarts resolve
	// spec via Releases[releaseID], so a stale snapshot would silently
	// drop the new env on the next container restart.
	for rid, snap := range meta.Releases {
		snap.Env = newEnv
		meta.Releases[rid] = snap
	}
	d.appMeta[key] = meta
	d.metaMu.Unlock()

	// Restart live containers so env changes apply without a redeploy.
	// ensureReleaseRunning only starts dead containers, so stop first.
	restarted := false
	if route, ok := d.router.GetRoute(orgID, appName); ok {
		rt := d.Runtime()
		for _, rel := range []string{route.ActiveReleaseID, route.StandbyReleaseID} {
			if rel == "" {
				continue
			}
			_ = rt.Stop(ctx, orgID, appName, rel)
			if _, err := d.ensureReleaseRunning(ctx, route, rel, upstreamFor(route, rel)); err != nil {
				d.audit.Record(AuditEvent{Type: "env_update_restart_failed", OrgID: orgID,
					AppName: appName, ReleaseID: rel, Detail: err.Error()})
			}
		}
		restarted = true
	}

	names := make([]string, 0, len(newEnv))
	for k := range newEnv {
		names = append(names, k)
	}
	sort.Strings(names)
	d.audit.Record(AuditEvent{Type: "env_updated", OrgID: orgID, AppName: appName,
		Detail: fmt.Sprintf("keys=%s restarted=%t", strings.Join(changed, ","), restarted)})
	d.persistNow()
	return names, nil
}

// upstreamFor picks the route's upstream matching a release id.
func upstreamFor(route RouteEntry, releaseID string) string {
	if route.ActiveReleaseID == releaseID {
		return route.ActiveUpstream
	}
	if route.StandbyReleaseID == releaseID {
		return route.StandbyUpstream
	}
	return ""
}

func splitTenantKey(key string) (orgID, appName string) {
	orgID, appName, _ = strings.Cut(key, "/")
	return orgID, appName
}

// generateDockerfile resolves the configured runtime into a generated
// Dockerfile for a Dockerfile-less promoted build dir (EXP-C). runtime=auto
// runs marker detection; an explicit go|node|python forces the runtime.
func generateDockerfile(cfg *config.Config, dir string, appPort int) error {
	var res detect.Result
	switch rt := strings.ToLower(strings.TrimSpace(cfg.App.Runtime)); rt {
	case "dockerfile":
		return ErrDockerfileMissing
	case "auto", "":
		r, err := detect.Detect(dir)
		if err != nil {
			return err
		}
		res = r
	default:
		forced, err := detect.ParseRuntime(rt)
		if err != nil {
			return err
		}
		res = detect.Result{Runtime: forced, Marker: "app.runtime"}
	}
	df, err := detect.Dockerfile(dir, res, appPort)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o644); err != nil {
		return fmt.Errorf("write generated Dockerfile: %w", err)
	}
	return nil
}

const (
	upstreamPortBase  = 18000
	upstreamPortRange = 1024
)

// allocatePort picks a container port that collides with neither live route
// upstreams nor anything still bound on the host — the latter catches
// containers left running after state.json loss, when seq resets into ports
// that were previously issued (F10). seq seeds the starting offset so
// allocation stays stable in the common path.
func (d *Daemon) allocatePort(seq int) int {
	inUse := make(map[int]bool)
	for _, e := range d.router.SnapshotRoutes() {
		for _, up := range []string{e.ActiveUpstream, e.StandbyUpstream} {
			if _, p, err := net.SplitHostPort(up); err == nil {
				var port int
				if _, err := fmt.Sscanf(p, "%d", &port); err == nil {
					inUse[port] = true
				}
			}
		}
	}
	// Reservations cover the allocate→bind window: the port isn't in the
	// route table until SwapRoute commits, which is after a potentially
	// minutes-long image build. Without them two concurrent deploys can
	// pick the same port and the loser fails at docker run.
	d.portMu.Lock()
	defer d.portMu.Unlock()
	if d.reservedPorts == nil {
		d.reservedPorts = make(map[int]bool)
	}
	for port := range d.reservedPorts {
		inUse[port] = true
	}
	for i := 0; i < upstreamPortRange; i++ {
		port := upstreamPortBase + (seq+i)%upstreamPortRange
		if inUse[port] || portBound(port) {
			continue
		}
		d.reservedPorts[port] = true
		return port
	}
	// Exhausted the range; fall back to seq-derived port and let the runtime
	// surface the bind error rather than silently choosing 0.
	return upstreamPortBase + seq%upstreamPortRange
}

// releasePort frees an allocation reservation once the route table
// (or a failed deploy) makes it authoritative.
func (d *Daemon) releasePort(port int) {
	d.portMu.Lock()
	delete(d.reservedPorts, port)
	d.portMu.Unlock()
}

// portBound reports whether something is already accepting TCP on the port.
func portBound(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// reapStaleReleases stops containers for releases that are no longer routed —
// history entries beyond active+standby. Standby stays alive for instant
// rollback; anything older is unmetered spend leaking (F3).
func (d *Daemon) reapStaleReleases(route RouteEntry) {
	rt := d.Runtime()
	for _, rec := range route.History {
		if rec.ReleaseID == "" || rec.ReleaseID == route.ActiveReleaseID || rec.ReleaseID == route.StandbyReleaseID {
			continue
		}
		_ = rt.Stop(context.Background(), route.OrgID, route.AppName, rec.ReleaseID)
	}
}

// upstreamPort parses the port out of a route upstream ("127.0.0.1:18001").
func upstreamPort(upstream string) int {
	_, p, err := net.SplitHostPort(upstream)
	if err != nil {
		return 0
	}
	var port int
	if _, err := fmt.Sscanf(p, "%d", &port); err != nil {
		return 0
	}
	return port
}

// ensureReleaseRunning restarts a release's container when it is dead,
// keeping the upstream the route already points to. Returns whether the
// container needed a restart.
func (d *Daemon) ensureReleaseRunning(ctx context.Context, route RouteEntry, releaseID, upstream string) (bool, error) {
	if releaseID == "" || upstream == "" {
		return false, nil
	}
	rt := d.Runtime()
	running, err := rt.Running(ctx, route.OrgID, route.AppName, releaseID)
	if err != nil {
		return false, err
	}
	if running {
		return false, nil
	}
	d.metaMu.RLock()
	meta := d.appMeta[tenantKey(route.OrgID, route.AppName)]
	// Prefer the spec snapshot taken at this release's deploy — the
	// current meta reflects the newest deploy and would silently upgrade
	// an old standby/rollback release's resources, env, and app dir.
	if snap, ok := meta.Releases[releaseID]; ok {
		meta = snap
	}
	d.metaMu.RUnlock()
	port := upstreamPort(upstream)
	if port == 0 {
		return false, fmt.Errorf("cannot parse upstream port %q", upstream)
	}
	sqliteHost := meta.PromotedDBPath
	if sqliteHost == "" {
		sqliteHost = d.resolveHostSQLitePath(route.OrgID, route.AppName, meta.SQLitePath)
	}
	newUpstream, err := rt.Start(ctx, ContainerSpec{
		OrgID:          route.OrgID,
		AppName:        route.AppName,
		ReleaseID:      releaseID,
		AppDir:         meta.AppDir,
		Port:           port,
		CPUMillicores:  meta.CPUMillicores,
		MemoryMB:       meta.MemoryMB,
		SQLitePath:     meta.SQLitePath,
		SQLiteHostPath: sqliteHost,
		Healthcheck:    meta.Healthcheck,
		Env:            d.containerEnv(route.OrgID, route.AppName, meta.Env),
	})
	if err != nil {
		return false, err
	}
	if newUpstream != upstream {
		return true, fmt.Errorf("restarted %s but upstream moved %s -> %s", releaseID, upstream, newUpstream)
	}
	d.audit.Record(AuditEvent{
		Type:      "container_restarted",
		OrgID:     route.OrgID,
		AppName:   route.AppName,
		ReleaseID: releaseID,
		Detail:    fmt.Sprintf("upstream=%s", upstream),
	})
	return true, nil
}

// ReconcileContainers walks persisted routes after LoadState and restarts
// containers that died while the daemon was down (boot reconcile, F3). Runs
// in the background from serve mode; failures are audited, not fatal.
func (d *Daemon) ReconcileContainers(ctx context.Context) {
	for _, route := range d.router.SnapshotRoutes() {
		if route.Halted {
			continue
		}
		d.metaMu.RLock()
		meta, hasMeta := d.appMeta[tenantKey(route.OrgID, route.AppName)]
		d.metaMu.RUnlock()
		// A demoted node keeps its route only as a P3c steering proxy
		// (ADR-017) — its containers must never be resurrected here.
		// Shadows own no route containers either; a leftover steer
		// route from a prior demotion must not spawn releases.
		if hasMeta && (meta.Demoted || meta.Shadow) {
			continue
		}
		for _, pair := range [][2]string{
			{route.ActiveReleaseID, route.ActiveUpstream},
			{route.StandbyReleaseID, route.StandbyUpstream},
		} {
			if _, err := d.ensureReleaseRunning(ctx, *route, pair[0], pair[1]); err != nil {
				d.audit.Record(AuditEvent{
					Type:    "container_restart_failed",
					OrgID:   route.OrgID,
					AppName: route.AppName,
					Detail:  err.Error(),
				})
			}
		}
		if hasMeta && meta.ReadReplicas && route.ActiveReleaseID != "" {
			d.restartEdgeReplica(route.OrgID, route.AppName, meta, route.ActiveReleaseID)
		}
	}
}

func NewDaemon(cgroupRoot, replicaRoot string) *Daemon {
	d := &Daemon{
		cgroups:       NewCgroupManager(cgroupRoot),
		storage:       NewStorageManager(replicaRoot),
		router:        NewCaddyRouter(),
		runtime:       NoopRuntime{},
		audit:         NewAuditLog(defaultAuditMaxEvents),
		pool:          NewWorkerPool(),
		appMeta:       make(map[string]AppMeta),
		bindings:      make(map[string]RepoBinding),
		tokens:        make(map[string]TokenRecord),
		deliveries:    make(map[string]time.Time),
		gitopsSem:     make(chan struct{}, 4),
		snapshots:     make(map[string]*SnapshotMetadata),
		alerts:        NewAlertEngine(),
		alertChannels: newAlertChannelStore(),
	}
	d.router.SetHealthPathProvider(func(orgID, appName string) string {
		d.metaMu.RLock()
		defer d.metaMu.RUnlock()
		return d.appMeta[tenantKey(orgID, appName)].Healthcheck
	})
	d.router.SetPrivateProvider(func(orgID, appName string) bool {
		d.metaMu.RLock()
		defer d.metaMu.RUnlock()
		return d.appMeta[tenantKey(orgID, appName)].Visibility == "private"
	})
	d.router.SetReadReplicaProvider(func(orgID, appName string) (string, bool) {
		return d.edgeReplicaReadUpstream(orgID, appName)
	})
	d.router.SetApplyErrorHandler(func(err error) {
		d.audit.Record(AuditEvent{Type: "caddy_apply_failed", Detail: err.Error()})
	})
	d.router.SetLastGoodWriter(func(caddyfile string) {
		dir := d.stateDir.Load()
		if dir == nil {
			return
		}
		if err := writeFileAtomic(filepath.Join(*dir, "route-table.last-good.caddyfile"), []byte(caddyfile), 0600); err != nil {
			d.audit.Record(AuditEvent{Type: "route_table_snapshot_failed", Detail: err.Error()})
		}
	})
	d.budget = NewBudgetTrackerWithCallbacks(
		func(orgID, appName string) {
			_, _ = d.syncWALIfPresent(orgID, appName)
			d.router.HaltRoute(orgID, appName)
			if route, ok := d.router.GetRoute(orgID, appName); ok && route.ActiveReleaseID != "" {
				_ = d.Runtime().Stop(context.Background(), orgID, appName, route.ActiveReleaseID)
			}
			d.audit.Record(AuditEvent{
				Type:    "budget_halted",
				OrgID:   orgID,
				AppName: appName,
			})
			d.persistNow()
		},
		func(orgID, appName string) {
			// Restart the container BEFORE resuming the route: resuming
			// first would route traffic at a corpse (permanent 502s) if
			// the restart fails. On failure the route stays halted and
			// the miss is audited — the next unhalt retries.
			if route, ok := d.router.GetRoute(orgID, appName); ok {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				_, err := d.ensureReleaseRunning(ctx, route, route.ActiveReleaseID, route.ActiveUpstream)
				cancel()
				if err != nil {
					d.audit.Record(AuditEvent{
						Type:    "container_restart_failed",
						OrgID:   orgID,
						AppName: appName,
						Detail:  err.Error(),
					})
					d.persistNow()
					return
				}
			}
			_ = d.router.ResumeRoute(orgID, appName)
			d.audit.Record(AuditEvent{
				Type:    "budget_unhalted",
				OrgID:   orgID,
				AppName: appName,
			})
			d.persistNow()
		},
	)
	d.budget.SetAlertCallback(func(orgID, appName string, state AppBudgetState) {
		d.audit.Record(AuditEvent{
			Type:    "budget_alert",
			OrgID:   orgID,
			AppName: appName,
			Detail:  fmt.Sprintf("spend=%.2f max=%.2f alert_at_pct=%.1f", state.CurrentUSD, state.MaxMonthlyUSD, state.AlertAtPct),
		})
		d.metaMu.RLock()
		notifier := d.notifier
		d.metaMu.RUnlock()
		if notifier != nil && notifier.URL != "" {
			payload := WebhookPayload{
				Event:         "budget_alert",
				OrgID:         orgID,
				AppName:       appName,
				SpendUSD:      state.CurrentUSD,
				MaxMonthlyUSD: state.MaxMonthlyUSD,
				AlertAtPct:    state.AlertAtPct,
				Halted:        state.Halted,
				Timestamp:     time.Now().UTC(),
			}
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_ = notifier.Notify(ctx, payload)
			}()
		}
	})
	// Alert rules (Paper 14b): evaluate on every budget-state mutation.
	// Every Daemon-level budget mutator persists state after the call, so
	// this callback only audits firing transitions — persisting here would
	// deadlock (budget methods run under d.mu; SaveState takes d.mu).
	d.budget.SetStateCallback(func(orgID, appName string, state AppBudgetState) {
		for _, ev := range d.alerts.Evaluate(orgID, appName, state) {
			ev.Timestamp = time.Now().UTC()
			d.audit.Record(ev)
		}
	})
	// Alert-rule transitions fan out to the org's configured webhook
	// channel (Paper 14b CHANNEL column). Delivery is async; failures
	// audit as alert_notify_failed.
	d.alerts.SetTransitionCallback(d.notifyAlertTransition)
	return d
}

func (d *Daemon) Budget() *BudgetTracker   { return d.budget }
func (d *Daemon) Cgroups() *CgroupManager  { return d.cgroups }
func (d *Daemon) Storage() *StorageManager { return d.storage }
func (d *Daemon) Router() *CaddyRouter     { return d.router }
func (d *Daemon) Audit() *AuditLog         { return d.audit }

func (d *Daemon) WorkerPool() *WorkerPool {
	d.metaMu.RLock()
	p := d.pool
	d.metaMu.RUnlock()
	if p != nil {
		return p
	}
	d.metaMu.Lock()
	defer d.metaMu.Unlock()
	if d.pool == nil {
		d.pool = NewWorkerPool()
	}
	return d.pool
}

// GateAddr sets the daemon's own reachable host:port for the forward_auth
// directive emitted on private-app routes (share-token gate).
func (d *Daemon) GateAddr(addr string) {
	d.router.SetGateAddr(addr)
}

func (d *Daemon) SetRuntime(rt ContainerRuntime) {
	d.metaMu.Lock()
	defer d.metaMu.Unlock()
	if rt == nil {
		rt = NoopRuntime{}
	}
	d.runtime = rt
}

func (d *Daemon) Runtime() ContainerRuntime {
	d.metaMu.RLock()
	defer d.metaMu.RUnlock()
	return d.runtime
}

func (d *Daemon) SetWebhookNotifier(n *WebhookNotifier) {
	d.metaMu.Lock()
	defer d.metaMu.Unlock()
	d.notifier = n
}

func (d *Daemon) resolveHostSQLitePath(orgID, appName, cfgPath string) string {
	if cfgPath == "" {
		return ""
	}
	if strings.HasPrefix(cfgPath, "/data/") || cfgPath == "/data" {
		return filepath.Join(d.storage.ReplicaDir(), "hostdata", orgID, appName, filepath.Base(cfgPath))
	}
	// Any other absolute path is a container path whose host backing must
	// stay inside the daemon storage root. Returning cfgPath verbatim
	// would bind-mount an arbitrary host directory (e.g. ~/.ssh, /etc)
	// into a tenant-run container — sqlite_path is tenant-controlled.
	// The container-side mount target is unchanged (SQLitePath); only
	// the host backing moves under hostdata/<org>/<app>/<path>.
	rel := strings.TrimPrefix(filepath.ToSlash(cfgPath), "/")
	return filepath.Join(d.storage.ReplicaDir(), "hostdata", orgID, appName, filepath.FromSlash(rel))
}

// resolveExisting resolves symlinks in the deepest existing ancestor of
// path and re-appends the missing tail lexically — the db file may not
// exist yet when a deploy first verifies the path.
func resolveExisting(path string) (string, error) {
	probe := path
	var tail []string
	for {
		if _, err := os.Lstat(probe); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return "", fmt.Errorf("no existing ancestor for %q", path)
		}
		tail = append(tail, filepath.Base(probe))
		probe = parent
	}
	resolved, err := filepath.EvalSymlinks(probe)
	if err != nil {
		return "", err
	}
	for i := len(tail) - 1; i >= 0; i-- {
		resolved = filepath.Join(resolved, tail[i])
	}
	return resolved, nil
}

// secureSQLiteHostPath verifies a resolved sqlite backing path stays inside
// this app's hostdata subtree and isn't a symlink. The container shares the
// bind-mounted directory and can swap the db (or a parent dir) for a
// symlink to any host file; host-side readers — litestream, WAL sync,
// snapshot restore — must not follow it outside hostdata/<org>/<app>.
// The check runs at spawn and on every sync/restore; a swap between the
// check and a reader's own open() remains a residual race litestream
// cannot close from outside.
func (d *Daemon) secureSQLiteHostPath(orgID, appName, hostPath string) (string, error) {
	if hostPath == "" {
		return "", nil
	}
	return securePathUnderTenant(filepath.Join(d.storage.ReplicaDir(), "hostdata", orgID, appName), hostPath)
}

// securePromotedDBPath confines a promoted node's live DB path to its
// edge-replica subtree (ADR-016) — same guarantees as
// secureSQLiteHostPath, different root.
func (d *Daemon) securePromotedDBPath(orgID, appName, hostPath string) (string, error) {
	if hostPath == "" {
		return "", nil
	}
	return securePathUnderTenant(filepath.Join(d.storage.ReplicaDir(), "edge", orgID, appName), hostPath)
}

// securePathUnderTenant is the shared containment check: lexical +
// resolved containment under root, no symlink escape.
func securePathUnderTenant(root, hostPath string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	absPath, err := filepath.Abs(hostPath)
	if err != nil {
		return "", err
	}
	// Lexical containment first — resolveHostSQLitePath output is already
	// Join-cleaned, but never trust the input shape.
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("sqlite path %q escapes tenant storage", hostPath)
	}
	resolvedRoot, err := resolveExisting(absRoot)
	if err != nil {
		return "", err
	}
	resolvedPath, err := resolveExisting(absPath)
	if err != nil {
		return "", err
	}
	rel, err = filepath.Rel(resolvedRoot, resolvedPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("sqlite path %q resolves outside tenant storage", hostPath)
	}
	if fi, err := os.Lstat(absPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("sqlite path %q is a symlink", hostPath)
	}
	return hostPath, nil
}

// secureReplicaURL confines file:// replica destinations to the app's
// replica subtree. replica_url is tenant-settable via deploy config and
// litestream replicate executes it as a host process — an unconstrained
// file:// path is an arbitrary host-file-write primitive. Remote schemes
// (s3/gs) carry no local path and pass through unchanged.
func (d *Daemon) secureReplicaURL(orgID, appName, replicaURL string) (string, error) {
	if !strings.HasPrefix(replicaURL, "file://") {
		return replicaURL, nil
	}
	u, err := url.Parse(replicaURL)
	if err != nil || u.Host != "" && u.Host != "localhost" {
		return "", fmt.Errorf("file replica url must be a local path")
	}
	tenantRoot := filepath.Join(d.storage.ReplicaDir(), orgID, appName)
	absRoot, err := filepath.Abs(tenantRoot)
	if err != nil {
		return "", err
	}
	absPath, err := filepath.Abs(u.Path)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("file replica path %q escapes tenant storage", u.Path)
	}
	// Resolved containment too — a container can swap a parent dir for a
	// symlink after the lexical check (same residual race class as
	// secureSQLiteHostPath).
	resolvedRoot, err := resolveExisting(absRoot)
	if err != nil {
		return "", err
	}
	resolvedPath, err := resolveExisting(absPath)
	if err != nil {
		return "", err
	}
	rel, err = filepath.Rel(resolvedRoot, resolvedPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("file replica path %q resolves outside tenant storage", u.Path)
	}
	return replicaURL, nil
}

func (d *Daemon) syncWALIfPresent(orgID, appName string) (*SnapshotMetadata, error) {
	d.metaMu.RLock()
	meta, ok := d.appMeta[tenantKey(orgID, appName)]
	d.metaMu.RUnlock()
	if !ok || (meta.SQLitePath == "" && meta.PromotedDBPath == "") {
		return nil, nil
	}

	// A promoted node's live DB is the edge-replica restore, not the
	// hostdata backing path — syncing the latter would snapshot a stale
	// or absent file and leave every drill receipt at rpo_bound_ms=-1
	// (ADR-016). Same resolution order as ensureReleaseRunning.
	resolved := meta.PromotedDBPath
	secure := d.secureSQLiteHostPath
	if resolved == "" {
		resolved = d.resolveHostSQLitePath(orgID, appName, meta.SQLitePath)
	} else {
		secure = d.securePromotedDBPath
	}
	if _, err := secure(orgID, appName, resolved); err != nil {
		return nil, err
	}
	if _, err := os.Stat(resolved); err == nil {
		snap, err := d.storage.SyncWAL(orgID, appName, resolved)
		if err != nil {
			return nil, err
		}
		d.recordSnapshot(orgID, appName, snap)
		return snap, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	if d.storage.HasReplica(orgID, appName) {
		snap, err := d.storage.Restore(orgID, appName, resolved)
		if err != nil {
			return nil, err
		}
		d.recordSnapshot(orgID, appName, snap)
		return snap, nil
	}
	return nil, nil
}

func (d *Daemon) SyncAllWAL() (int, error) {
	type appPair struct {
		orgID   string
		appName string
	}

	d.metaMu.RLock()
	pairs := make([]appPair, 0, len(d.appMeta))
	for _, meta := range d.appMeta {
		pairs = append(pairs, appPair{
			orgID:   meta.OrgID,
			appName: meta.AppName,
		})
	}
	d.metaMu.RUnlock()

	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].orgID != pairs[j].orgID {
			return pairs[i].orgID < pairs[j].orgID
		}
		return pairs[i].appName < pairs[j].appName
	})

	synced := 0
	var errs []error
	for _, p := range pairs {
		unlock := d.lockTenant(p.orgID, p.appName)
		snap, err := d.syncWALIfPresent(p.orgID, p.appName)
		unlock()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if snap != nil {
			synced++
		}
	}
	return synced, errors.Join(errs...)
}

func (d *Daemon) recordSnapshot(orgID, appName string, snap *SnapshotMetadata) {
	if snap == nil {
		return
	}
	d.metaMu.Lock()
	cp := *snap
	d.snapshots[tenantKey(orgID, appName)] = &cp
	d.metaMu.Unlock()
}

func (d *Daemon) lockTenant(orgID, appName string) func() {
	key := tenantKey(orgID, appName)
	val, _ := d.tenantLocks.LoadOrStore(key, &sync.Mutex{})
	mu := val.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (d *Daemon) Deploy(cfg *config.Config, releaseID string) (*DeploymentResult, error) {
	return d.DeployWithSource(cfg, releaseID, "")
}

// DeployWithSource is the single deploy funnel (CLI, webhook, MCP, preview).
// sourceRef resolves through the content-addressed store into the build dir
// the release is actually built from; empty keeps the local-process cwd.
func (d *Daemon) DeployWithSource(cfg *config.Config, releaseID, sourceRef string) (*DeploymentResult, error) {
	if cfg == nil {
		return nil, errors.New("config is required")
	}
	return d.deployWithSourceNS(cfg, releaseID, sourceRef, cfg.App.OrgID, cfg.App.Name)
}

// deployWithSourceNS resolves sourceRef in the (orgID, appName) namespace —
// previews stage tarballs under the PARENT app's namespace, so they resolve
// against it even though the deployed app name is the preview slug.
func (d *Daemon) deployWithSourceNS(cfg *config.Config, releaseID, sourceRef, orgID, appName string) (*DeploymentResult, error) {
	if cfg == nil {
		return nil, errors.New("config is required")
	}
	start := time.Now()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}

	buildDir := ""
	if sourceRef == "" {
		// Redeploy: reuse the app's previously staged source so callers
		// (console redeploy, CI retry) don't need to re-upload the tarball.
		d.metaMu.RLock()
		if m, ok := d.appMeta[tenantKey(cfg.App.OrgID, cfg.App.Name)]; ok {
			sourceRef = m.SourceRef
		}
		d.metaMu.RUnlock()
	}
	if sourceRef == "" {
		// Only the real docker runtime can turn "." into a host-directory
		// build — noop and test stub runtimes never execute it, so
		// embedded deploys keep the legacy context. Under docker, ""
		// would ship the daemon's own working directory as the app.
		if _, docker := d.Runtime().(*DockerRuntime); docker {
			return nil, fmt.Errorf("%w: deploy requires source_ref or a previously staged source", ErrSourceNotFound)
		}
		buildDir = "."
	}
	if sourceRef != "" {
		sources := d.Sources()
		if sources == nil {
			return nil, fmt.Errorf("source_ref requires a bound state dir")
		}
		dir, err := sources.Resolve(orgID, appName, sourceRef)
		if err != nil {
			return nil, err
		}
		buildDir = dir
	}

	unlock := d.lockTenant(cfg.App.OrgID, cfg.App.Name)
	defer unlock()

	// Idempotent deploy: release_id is the dedupe key (EXP-A). Same release
	// already in history returns the recorded deployment without rebuilding;
	// reusing an id with different inputs is RELEASE_EXISTS, not a no-op.
	if releaseID != "" {
		if route, ok := d.router.GetRoute(cfg.App.OrgID, cfg.App.Name); ok {
			for _, rec := range route.History {
				if rec.ReleaseID != releaseID {
					continue
				}
				d.metaMu.RLock()
				meta, hasMeta := d.appMeta[tenantKey(cfg.App.OrgID, cfg.App.Name)]
				d.metaMu.RUnlock()
				if hasMeta {
					// The fingerprint must cover every deploy input that
					// changes runtime behavior — env, storage paths and
					// replica/sync settings included — or a redeploy with
					// rotated secrets silently no-ops as "idempotent".
					wantReplica := cfg.Storage.ReplicaURL
					if wantReplica == "" {
						wantReplica = d.managedReplicaURL(cfg.App.OrgID, cfg.App.Name)
					}
					if meta.Domain != cfg.App.Domain ||
						meta.Healthcheck != cfg.App.Healthcheck ||
						meta.CPUMillicores != cfg.Resources.CPUMillicores ||
						meta.MemoryMB != cfg.Resources.MemoryMB ||
						meta.SourceRef != sourceRef ||
						meta.SQLitePath != cfg.Storage.SQLitePath ||
						meta.ReplicaURL != wantReplica ||
						meta.SyncMs != cfg.Storage.SyncMs ||
						!envMapEqual(meta.Env, cfg.Env) {
						return nil, fmt.Errorf("%w: %q was deployed with different inputs", ErrReleaseExists, releaseID)
					}
				}
				res := &DeploymentResult{
					OrgID:       cfg.App.OrgID,
					AppName:     cfg.App.Name,
					ReleaseID:   releaseID,
					ActiveColor: rec.Color,
					Upstream:    rec.Upstream,
					Route:       route,
					Idempotent:  true,
				}
				res.Budget, _ = d.budget.State(cfg.App.OrgID, cfg.App.Name)
				return res, nil
			}
		}
	}

	if err := d.budget.RegisterApp(cfg.App.OrgID, cfg.App.Name, cfg.Budget.MaxMonthlyUSD, cfg.Budget.AlertAtPct); err != nil {
		return nil, err
	}
	if err := d.budget.CheckAllowed(cfg.App.OrgID, cfg.App.Name); err != nil {
		return nil, err
	}
	// Parent aggregate (EXP-D): a deploy is blocked when the parent plus
	// its live preview children would already exceed the parent cap.
	if _, _, isPreview := d.previewParentOf(tenantKey(cfg.App.OrgID, cfg.App.Name)); !isPreview {
		if st, _ := d.budget.State(cfg.App.OrgID, cfg.App.Name); st.MaxMonthlyUSD > 0 &&
			d.aggregateSpend(cfg.App.OrgID, cfg.App.Name) >= st.MaxMonthlyUSD {
			return nil, fmt.Errorf("%w: aggregate spend including previews exceeds cap %.2f", ErrBudgetExceeded, st.MaxMonthlyUSD)
		}
	}

	cgLimits, err := d.cgroups.Apply(cfg.App.OrgID, cfg.App.Name, cfg.Resources.CPUMillicores, cfg.Resources.MemoryMB)
	if err != nil {
		return nil, err
	}

	key := tenantKey(cfg.App.OrgID, cfg.App.Name)

	// First-claim-wins domain policy: a second app claiming the same domain
	// must fail here — a duplicate site address in the table would make
	// Caddy reject the whole /load and take every route down.
	d.metaMu.Lock()
	for k, m := range d.appMeta {
		if k != key && m.Domain == cfg.App.Domain {
			d.metaMu.Unlock()
			return nil, fmt.Errorf("%w: %q held by %s/%s", ErrDomainConflict, cfg.App.Domain, m.OrgID, m.AppName)
		}
	}
	prevMeta, hadMeta := d.appMeta[key]
	replicaURL := cfg.Storage.ReplicaURL
	if replicaURL == "" {
		replicaURL = d.managedReplicaURL(cfg.App.OrgID, cfg.App.Name)
	}
	d.appMeta[key] = AppMeta{
		OrgID:              cfg.App.OrgID,
		AppName:            cfg.App.Name,
		Domain:             cfg.App.Domain,
		Healthcheck:        cfg.App.Healthcheck,
		SQLitePath:         cfg.Storage.SQLitePath,
		ReplicaURL:         replicaURL,
		SyncMs:             cfg.Storage.SyncMs,
		ReadReplicas:       cfg.Storage.ReadReplicas,
		ReadReplicaMaxLagS: cfg.Storage.ReadReplicaMaxLagS,
		AppDir: func() string {
			p, err := filepath.Abs(buildDir)
			if err != nil {
				return buildDir
			}
			return p
		}(),
		CPUMillicores: cfg.Resources.CPUMillicores,
		MemoryMB:      cfg.Resources.MemoryMB,
		Env:           cfg.Env,
		SourceRef:     sourceRef,
		MaxMonthlyUSD: cfg.Budget.MaxMonthlyUSD,
		AlertAtPct:    cfg.Budget.AlertAtPct,
		// A redeploy on a promoted node (ADR-016) stays the writer and
		// must keep writing the promoted DB path — dropping it would
		// silently point sqlite at an empty hostdata file. The fence
		// token itself is not carried: its cycle already closed.
		Promoted:       prevMeta.Promoted,
		PromotedDBPath: prevMeta.PromotedDBPath,
		SteerAddr:      prevMeta.SteerAddr,
		Visibility:     prevMeta.Visibility,
		ShareHashes:    prevMeta.ShareHashes,
		// Carry release spec snapshots forward — rebuilding the map
		// each deploy would orphan every older release's spec, and a
		// standby/rollback restart would silently inherit the newest
		// deploy's config.
		Releases: prevMeta.Releases,
	}
	d.metaMu.Unlock()
	restoreMeta := func() {
		d.metaMu.Lock()
		defer d.metaMu.Unlock()
		if hadMeta {
			d.appMeta[key] = prevMeta
		} else {
			delete(d.appMeta, key)
		}
	}

	snap, err := d.syncWALIfPresent(cfg.App.OrgID, cfg.App.Name)
	if err != nil {
		restoreMeta()
		return nil, err
	}

	d.mu.Lock()
	d.seq++
	seq := d.seq
	d.mu.Unlock()
	if releaseID == "" {
		releaseID = fmt.Sprintf("rel-%d", seq)
	}
	// Snapshot this release's spec so ensureReleaseRunning can restart
	// it faithfully later — standby/rollback/recovery must not inherit
	// whatever config a newer deploy changed.
	d.metaMu.Lock()
	if m, ok := d.appMeta[key]; ok {
		if m.Releases == nil {
			m.Releases = make(map[string]AppMeta)
		}
		spec := m
		spec.Releases = nil
		m.Releases[releaseID] = spec
		// Bound the snapshot map — route history keeps 5 releases. The
		// just-deployed release is always retained; older snapshots are
		// best-effort (a missing one falls back to current meta).
		for len(m.Releases) > maxReleaseHistory+1 {
			deleted := false
			for k := range m.Releases {
				if k != releaseID {
					delete(m.Releases, k)
					deleted = true
					break
				}
			}
			if !deleted {
				break
			}
		}
		d.appMeta[key] = m
	}
	d.metaMu.Unlock()
	upstreamPort := d.allocatePort(seq)
	portReserved := true
	defer func() {
		if portReserved {
			d.releasePort(upstreamPort)
		}
	}()

	// EXP-C zero-config: a promoted build dir without a Dockerfile gets a
	// generated one. Only daemon-owned dirs (sourceRef != "") are touched —
	// writing into a caller's "." would mutate their tree. The generated
	// EXPOSE documents spec.Port; the runtime injects the authoritative
	// PORT env at container start.
	if sourceRef != "" && !detect.HasDockerfile(buildDir) {
		if err := generateDockerfile(cfg, buildDir, upstreamPort); err != nil {
			restoreMeta()
			return nil, err
		}
	}

	coldStartBegin := time.Now()
	rt := d.Runtime()
	upstream, err := rt.Start(context.Background(), ContainerSpec{
		OrgID:          cfg.App.OrgID,
		AppName:        cfg.App.Name,
		ReleaseID:      releaseID,
		AppDir:         buildDir,
		Port:           upstreamPort,
		CPUMillicores:  cfg.Resources.CPUMillicores,
		MemoryMB:       cfg.Resources.MemoryMB,
		SQLitePath:     cfg.Storage.SQLitePath,
		SQLiteHostPath: d.resolveHostSQLitePath(cfg.App.OrgID, cfg.App.Name, cfg.Storage.SQLitePath),
		Healthcheck:    cfg.App.Healthcheck,
		Env:            d.containerEnv(cfg.App.OrgID, cfg.App.Name, cfg.Env),
	})
	if err != nil {
		restoreMeta()
		return nil, err
	}
	route, err := d.router.SwapRoute(cfg.App.OrgID, cfg.App.Name, cfg.App.Domain, releaseID, upstream)
	if err != nil {
		_ = rt.Stop(context.Background(), cfg.App.OrgID, cfg.App.Name, releaseID)
		restoreMeta()
		return nil, err
	}
	// Route committed — the route table now owns this port; drop the
	// reservation so it can be reused after the app is deleted.
	portReserved = false
	d.reapStaleReleases(route)
	coldStartMs := time.Since(coldStartBegin).Milliseconds()
	deployMs := time.Since(start).Milliseconds()

	if sourceRef != "" {
		if sources := d.Sources(); sources != nil {
			// Keep the standby release's tree too — rollback restarts
			// rebuild from prevMeta.SourceRef. GC the *source* namespace
			// (orgID/appName): for previews cfg.App.Name is the slug while
			// the staged tree lives under the parent app's builds root —
			// and the parent's own live tree shares that namespace, so it
			// must be kept or a preview deploy reaps the running app's
			// source.
			keep := []string{sourceRef, prevMeta.SourceRef}
			if appName != cfg.App.Name {
				d.metaMu.RLock()
				if parentMeta, ok := d.appMeta[tenantKey(orgID, appName)]; ok {
					keep = append(keep, parentMeta.SourceRef)
				}
				d.metaMu.RUnlock()
			}
			// Sibling preview children stage into this same namespace —
			// keep their live trees or GC reaps a running preview's source.
			keep = append(keep, d.previewSourceRefs(orgID, appName)...)
			_ = sources.GC(orgID, appName, keep...)
		}
	}

	budgetState, _ := d.budget.State(cfg.App.OrgID, cfg.App.Name)

	d.audit.Record(AuditEvent{
		Type:      "deploy",
		OrgID:     cfg.App.OrgID,
		AppName:   cfg.App.Name,
		ReleaseID: releaseID,
		Detail:    fmt.Sprintf("color=%s upstream=%s", route.ActiveColor, upstream),
	})
	d.persistNow()
	d.startReplica(cfg)
	d.maybeStartEdgeReplica(cfg, buildDir, releaseID)

	return &DeploymentResult{
		OrgID:        cfg.App.OrgID,
		AppName:      cfg.App.Name,
		ReleaseID:    releaseID,
		ActiveColor:  route.ActiveColor,
		Upstream:     upstream,
		DeployTimeMs: deployMs,
		ColdStartMs:  coldStartMs,
		Route:        route,
		Cgroup:       cgLimits,
		Budget:       budgetState,
		LastSnapshot: snap,
	}, nil
}

func (d *Daemon) Rollback(orgID, appName string) (RouteEntry, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return RouteEntry{}, err
	}

	unlock := d.lockTenant(orgID, appName)
	defer unlock()

	if err := d.budget.CheckAllowed(orgID, appName); err != nil {
		if _, ok := d.router.GetRoute(orgID, appName); !ok {
			return RouteEntry{}, fmt.Errorf("%w for %s/%s", ErrNoRouteFound, orgID, appName)
		}
		return RouteEntry{}, err
	}

	if _, err := d.syncWALIfPresent(orgID, appName); err != nil {
		return RouteEntry{}, err
	}

	route, err := d.router.Rollback(orgID, appName)
	if err != nil {
		return RouteEntry{}, err
	}
	d.audit.Record(AuditEvent{
		Type:      "rollback",
		OrgID:     orgID,
		AppName:   appName,
		ReleaseID: route.ActiveReleaseID,
		Detail:    fmt.Sprintf("color=%s upstream=%s", route.ActiveColor, route.ActiveUpstream),
	})
	d.persistNow()
	return route, nil
}

func (d *Daemon) RecordSpend(orgID, appName string, deltaUSD float64) (AppBudgetState, error) {
	// BudgetTracker has its own lock; do NOT hold d.mu here — the halt /
	// unhalt / alert callbacks it may invoke call persistNow, which needs
	// d.mu (persistNow contract: never invoked while d.mu is held).
	st, err := d.budget.RecordSpend(orgID, appName, deltaUSD)
	// Metering ingress (CP-2): ledger state flows UP to the control plane
	// when linked — one direction only, CP never writes this ledger. The
	// cumulative month total rides alongside the delta so CP can upsert
	// rather than append — a dropped event self-heals on the next report.
	// Applied spend reports even when the breaker tripped (the error still
	// returns a state snapshot) — capping must not hide the cap-crossing
	// spend from the console.
	if st.BillingMonth != "" {
		// The ledger mutated (the breaker error still returns the applied
		// snapshot) — persist and report before surfacing the error, or a
		// restart would forget both the cap-crossing spend and the halt.
		d.persistNow()
		go d.reportEvent("metering", map[string]string{
			"org": orgID, "app": appName, "month": st.BillingMonth,
			"delta_usd": fmt.Sprintf("%.6f", deltaUSD),
			"total_usd": fmt.Sprintf("%.6f", st.CurrentUSD),
		})
	}
	if err != nil {
		return st, err
	}
	// Hierarchical cap (EXP-D): when a preview's spend pushes its parent's
	// aggregate (parent + all children) over the parent's cap, the preview
	// halts — never the production app.
	if pOrg, pApp, ok := d.previewParentOf(tenantKey(orgID, appName)); ok {
		if pState, _ := d.budget.State(pOrg, pApp); pState.MaxMonthlyUSD > 0 &&
			d.aggregateSpend(pOrg, pApp) >= pState.MaxMonthlyUSD {
			d.router.HaltRoute(orgID, appName)
			d.audit.Record(AuditEvent{
				Type:    "preview_cap_halt",
				OrgID:   orgID,
				AppName: appName,
				Detail:  fmt.Sprintf("aggregate breached parent %s/%s cap %.2f", pOrg, pApp, pState.MaxMonthlyUSD),
			})
		}
	} else if st.MaxMonthlyUSD > 0 && d.aggregateSpend(orgID, appName) >= st.MaxMonthlyUSD {
		// Parent side of the same cap: spend on the production app counts
		// toward the aggregate too — when it pushes parent+previews over
		// the cap, the preview children halt (never the production app).
		for _, child := range d.previewChildrenOf(orgID, appName) {
			d.router.HaltRoute(orgID, child)
			d.audit.Record(AuditEvent{
				Type:    "preview_cap_halt",
				OrgID:   orgID,
				AppName: child,
				Detail:  fmt.Sprintf("aggregate breached parent %s/%s cap %.2f", orgID, appName, st.MaxMonthlyUSD),
			})
		}
	}
	d.persistNow()
	return st, nil
}

func (d *Daemon) SetMaxBudget(orgID, appName string, maxMonthlyUSD float64) (AppBudgetState, error) {
	// No d.mu: budget callbacks invoked here call persistNow (needs d.mu).
	st, err := d.budget.SetMaxBudget(orgID, appName, maxMonthlyUSD)
	d.mu.Lock()
	if err == nil {
		d.audit.Record(AuditEvent{
			Type:    "budget_updated",
			OrgID:   orgID,
			AppName: appName,
			Detail:  fmt.Sprintf("max_monthly_usd=%.2f", maxMonthlyUSD),
		})
	}
	d.mu.Unlock()
	if err != nil {
		return AppBudgetState{}, err
	}
	d.persistNow()
	return st, nil
}

func (d *Daemon) SetCanaryWeight(orgID, appName string, standbyPct int) (RouteEntry, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return RouteEntry{}, err
	}

	d.mu.Lock()
	route, err := d.router.SetCanaryWeight(orgID, appName, standbyPct)
	if err == nil {
		d.audit.Record(AuditEvent{
			Type:      "canary",
			OrgID:     orgID,
			AppName:   appName,
			ReleaseID: route.StandbyReleaseID,
			Detail:    fmt.Sprintf("canary_weight=%d", route.CanaryWeight),
		})
	}
	d.mu.Unlock()
	if err != nil {
		return RouteEntry{}, err
	}
	d.persistNow()
	return route, nil
}

func (d *Daemon) AppLogs(ctx context.Context, orgID, appName, releaseID string, tail int) (string, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return "", err
	}
	if releaseID == "" {
		route, ok := d.router.GetRoute(orgID, appName)
		if !ok || route.ActiveReleaseID == "" {
			return "", fmt.Errorf("%w for %s/%s", ErrNoRouteFound, orgID, appName)
		}
		releaseID = route.ActiveReleaseID
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return d.Runtime().Logs(ctx, orgID, appName, releaseID, tail)
}

func (d *Daemon) SetOrgQuota(orgID string, maxMonthlyUSD float64) (OrgSpendSummary, error) {
	// No d.mu around SetOrgQuota: it can halt orgs over the lowered quota,
	// and the halt callback calls persistNow (needs d.mu).
	if err := d.budget.SetOrgQuota(orgID, maxMonthlyUSD); err != nil {
		return OrgSpendSummary{}, err
	}
	d.mu.Lock()
	d.audit.Record(AuditEvent{
		Type:   "org_quota_updated",
		OrgID:  orgID,
		Detail: fmt.Sprintf("max_monthly_usd=%.2f", maxMonthlyUSD),
	})
	summary := d.budget.OrgSummary(orgID)
	d.mu.Unlock()
	d.persistNow()
	return summary, nil
}

func (d *Daemon) OrgSummary(orgID string) (OrgSpendSummary, error) {
	if !config.IsValidSlug(orgID) {
		return OrgSpendSummary{}, errors.New("org_id must be a valid lowercase alphanumeric slug")
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.budget.OrgSummary(orgID), nil
}

func (d *Daemon) RolloverAll(now time.Time) int {
	// No d.mu around the budget call: rollover can fire halt/unhalt
	// callbacks that call persistNow (needs d.mu).
	count := d.budget.RolloverAll(now)
	d.mu.Lock()
	if count > 0 {
		d.audit.Record(AuditEvent{
			Type:   "rollover",
			Detail: fmt.Sprintf("rolled_over=%d month=%s", count, now.UTC().Format("2006-01")),
		})
	}
	d.mu.Unlock()
	if count > 0 {
		d.persistNow()
	}
	return count
}

func (d *Daemon) DeleteApp(orgID, appName string) error {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return err
	}

	unlock := d.lockTenant(orgID, appName)
	defer unlock()

	key := tenantKey(orgID, appName)
	route, hasRoute := d.router.GetRoute(orgID, appName)
	d.metaMu.RLock()
	meta, hasMeta := d.appMeta[key]
	d.metaMu.RUnlock()

	if !hasRoute && !hasMeta {
		return fmt.Errorf("%w for %s/%s", ErrNoRouteFound, orgID, appName)
	}

	if hasRoute {
		rt := d.Runtime()
		if route.ActiveReleaseID != "" {
			_ = rt.Stop(context.Background(), orgID, appName, route.ActiveReleaseID)
		}
		if route.StandbyReleaseID != "" && route.StandbyReleaseID != route.ActiveReleaseID {
			_ = rt.Stop(context.Background(), orgID, appName, route.StandbyReleaseID)
		}
	}

	d.router.DeleteRoute(orgID, appName)

	d.metaMu.Lock()
	delete(d.appMeta, key)
	delete(d.snapshots, key)
	d.metaMu.Unlock()

	// A preview deleted through the generic path must still roll its
	// accrued spend up to the parent — aggregateSpend counts previews via
	// live appMeta, so dropping the linkage first would launder the spend
	// out of the parent's cap enforcement.
	if hasMeta && meta.Preview != nil {
		d.rollupPreviewSpend(orgID, appName, meta.Preview.ParentApp)
	}

	_ = os.RemoveAll(filepath.Join(d.cgroups.rootDir, "smallcloud", orgID, appName))
	if sources := d.Sources(); sources != nil {
		sources.DeleteAppData(orgID, appName)
	}

	d.audit.Record(AuditEvent{
		Type:      "delete",
		OrgID:     orgID,
		AppName:   appName,
		ReleaseID: route.ActiveReleaseID,
	})
	d.stopReplica(orgID, appName)
	d.stopEdgeReplica(orgID, appName)
	d.persistNow()

	return nil
}

func (d *Daemon) Status(orgID, appName string) (AppStatus, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return AppStatus{}, err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	d.metaMu.RLock()
	meta := d.appMeta[tenantKey(orgID, appName)]
	snap := d.snapshots[tenantKey(orgID, appName)]
	var snapCopy *SnapshotMetadata
	if snap != nil {
		cp := *snap
		snapCopy = &cp
	}
	visibility := meta.Visibility
	sourceRef := meta.SourceRef
	shadow := meta.Shadow
	promoted := meta.Promoted
	demoted := meta.Demoted
	var lastDrill *DrillReceipt
	if meta.LastDrill != nil {
		r := *meta.LastDrill
		lastDrill = &r
	}
	drillHistory := append([]DrillReceipt(nil), meta.DrillHistory...)
	d.metaMu.RUnlock()

	// Shadow replicas (edge P3a) have no route or budget — report
	// their replica state honestly instead of ErrNoRouteFound.
	if shadow {
		return AppStatus{
			OrgID: orgID, AppName: appName, Shadow: true,
			EdgeReplica: d.edgeReplicaStatus(tenantKey(orgID, appName)),
		}, nil
	}
	if demoted {
		// A fenced previous primary has no budget — report the demotion
		// honestly. It may still hold a route: P3c steering (ADR-017)
		// keeps the domain as a proxy to the promoted writer.
		st := AppStatus{OrgID: orgID, AppName: appName, Demoted: true}
		if route, ok := d.router.GetRoute(orgID, appName); ok {
			st.Route = route
		}
		return st, nil
	}

	budgetState, hasBudget := d.budget.State(orgID, appName)
	if !hasBudget && !promoted {
		// A promoted app (ADR-016) has a route but may lack a budget
		// entry when its deploy spec predates budget fields — report
		// it honestly rather than 404ing a live route.
		return AppStatus{}, fmt.Errorf("%w for %s/%s", ErrNoRouteFound, orgID, appName)
	}
	route, ok := d.router.GetRoute(orgID, appName)
	if !ok {
		return AppStatus{}, fmt.Errorf("%w for %s/%s", ErrNoRouteFound, orgID, appName)
	}

	return AppStatus{
		OrgID:         orgID,
		AppName:       appName,
		Route:         route,
		Budget:        budgetState,
		MeteringStale: d.MeteringStale(),
		LastSnapshot:  snapCopy,
		Litestream:    d.replicaStatus(tenantKey(orgID, appName)),
		EdgeReplica:   d.edgeReplicaStatus(tenantKey(orgID, appName)),
		Usage:         d.usageFor(orgID, appName),
		Visibility:    visibility,
		SourceRef:     sourceRef,
		Promoted:      promoted,
		LastDrill:     lastDrill,
		DrillHistory:  drillHistory,
	}, nil
}

func (d *Daemon) ListApps() []AppStatus {
	d.mu.Lock()
	defer d.mu.Unlock()

	routes := d.router.SnapshotRoutes()

	d.metaMu.RLock()
	metaCopy := make(map[string]AppMeta, len(d.appMeta))
	for k, v := range d.appMeta {
		metaCopy[k] = v
	}
	snapCopy := make(map[string]*SnapshotMetadata, len(d.snapshots))
	for k, v := range d.snapshots {
		if v == nil {
			continue
		}
		cp := *v
		snapCopy[k] = &cp
	}
	d.metaMu.RUnlock()

	keys := make(map[string]struct{}, len(routes)+len(metaCopy))
	for k := range routes {
		keys[k] = struct{}{}
	}
	for k := range metaCopy {
		keys[k] = struct{}{}
	}

	apps := make([]AppStatus, 0, len(keys))
	for k := range keys {
		meta, hasMeta := metaCopy[k]
		routePtr, hasRoute := routes[k]

		orgID := meta.OrgID
		appName := meta.AppName
		var route RouteEntry
		if hasRoute && routePtr != nil {
			route = *routePtr
			if orgID == "" {
				orgID = route.OrgID
			}
			if appName == "" {
				appName = route.AppName
			}
		}
		if (orgID == "" || appName == "") && hasMeta {
			if parts := strings.SplitN(k, "/", 2); len(parts) == 2 {
				if orgID == "" {
					orgID = parts[0]
				}
				if appName == "" {
					appName = parts[1]
				}
			}
		}

		budgetState, _ := d.budget.State(orgID, appName)

		var snap *SnapshotMetadata
		if s, ok := snapCopy[k]; ok && s != nil {
			cp := *s
			snap = &cp
		}

		var lastDrill *DrillReceipt
		if meta.LastDrill != nil {
			r := *meta.LastDrill
			lastDrill = &r
		}
		apps = append(apps, AppStatus{
			OrgID:        orgID,
			AppName:      appName,
			Route:        route,
			Budget:       budgetState,
			LastSnapshot: snap,
			Visibility:   meta.Visibility,
			SourceRef:    meta.SourceRef,
			Shadow:       meta.Shadow,
			Promoted:     meta.Promoted,
			Demoted:      meta.Demoted,
			LastDrill:    lastDrill,
			DrillHistory: append([]DrillReceipt(nil), meta.DrillHistory...),
		})
	}

	sort.Slice(apps, func(i, j int) bool {
		if apps[i].OrgID != apps[j].OrgID {
			return apps[i].OrgID < apps[j].OrgID
		}
		return apps[i].AppName < apps[j].AppName
	})

	return apps
}

func readAndUnmarshalDaemonState(path string, verifySidecar bool) (DaemonState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return DaemonState{}, err
	}
	if len(data) == 0 {
		return DaemonState{}, fmt.Errorf("corrupt daemon state %q: empty file", path)
	}
	if verifySidecar {
		sidecar, err := os.ReadFile(path + ".sha256")
		if err == nil {
			expected := strings.ToLower(strings.TrimSpace(string(sidecar)))
			sum := sha256.Sum256(data)
			actual := hex.EncodeToString(sum[:])
			if expected == "" || actual != expected {
				return DaemonState{}, fmt.Errorf("corrupt daemon state %q: sha256 checksum mismatch", path)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return DaemonState{}, fmt.Errorf("read daemon state checksum %q: %w", path+".sha256", err)
		}
	}

	var st DaemonState
	if err := json.Unmarshal(data, &st); err != nil {
		return DaemonState{}, fmt.Errorf("decode daemon state %q: %w", path, err)
	}
	return st, nil
}

func (d *Daemon) LoadState(path string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	recoveredFromBackup := false
	st, err := readAndUnmarshalDaemonState(path, true)
	if err != nil {
		bakSt, bakErr := readAndUnmarshalDaemonState(path+".bak", false)
		if bakErr == nil {
			st = bakSt
			recoveredFromBackup = true
		} else if errors.Is(err, os.ErrNotExist) {
			if errors.Is(bakErr, os.ErrNotExist) {
				return nil
			}
			return bakErr
		} else {
			return err
		}
	}

	if d.stateKey != nil {
		for k, v := range st.AppMeta {
			env, err := unsealEnvMap(d.stateKey, v.Env)
			if err != nil {
				return fmt.Errorf("unseal env for %s/%s: %w", v.OrgID, v.AppName, err)
			}
			v.Env = env
			// Per-release spec snapshots carry their own Env copy —
			// unseal it too or ensureReleaseRunning would restart a
			// release with sealed blobs as literal env values.
			for rid, spec := range v.Releases {
				senv, err := unsealEnvMap(d.stateKey, spec.Env)
				if err != nil {
					return fmt.Errorf("unseal release %s env for %s/%s: %w", rid, v.OrgID, v.AppName, err)
				}
				spec.Env = senv
				v.Releases[rid] = spec
			}
			st.AppMeta[k] = v
		}
	} else {
		for _, v := range st.AppMeta {
			envs := make([]map[string]string, 0, len(v.Releases)+1)
			envs = append(envs, v.Env)
			for _, spec := range v.Releases {
				envs = append(envs, spec.Env)
			}
			for _, env := range envs {
				for _, e := range env {
					if len(e) >= len(sealPrefix) && e[:len(sealPrefix)] == sealPrefix {
						return fmt.Errorf("state %q contains sealed env but SMALLCLOUD_STATE_KEY is unset", path)
					}
				}
			}
		}
	}

	// Alert-channel webhook secrets get the same at-rest treatment as
	// app env: sealed when SMALLCLOUD_STATE_KEY is set, plaintext
	// tolerated (and sealed on next save) when it is not.
	if d.stateKey != nil {
		for k, c := range st.AlertChannels {
			if c.Secret == "" ||
				!(len(c.Secret) >= len(sealPrefix) && c.Secret[:len(sealPrefix)] == sealPrefix) {
				continue // empty or legacy plaintext — sealed on next save
			}
			plain, err := unsealSecret(d.stateKey, c.Secret)
			if err != nil {
				if errors.Is(err, errNotSealedBlob) {
					continue // plaintext that happens to carry the prefix
				}
				return fmt.Errorf("unseal alert channel secret for %s: %w", c.OrgID, err)
			}
			c.Secret = plain
			st.AlertChannels[k] = c
		}
	} else {
		for _, c := range st.AlertChannels {
			if len(c.Secret) >= len(sealPrefix) && c.Secret[:len(sealPrefix)] == sealPrefix {
				return fmt.Errorf("state %q contains sealed alert channel secrets but SMALLCLOUD_STATE_KEY is unset", path)
			}
		}
	}

	d.seq = st.Seq
	d.budget.RestoreStates(st.Budgets)
	d.alerts.Restore(st.Alerts)
	d.alertChannels.restore(st.AlertChannels)
	d.budget.mu.Lock()
	d.budget.orgQuotas = make(map[string]float64, len(st.OrgQuotas))
	for k, v := range st.OrgQuotas {
		d.budget.orgQuotas[k] = v
	}
	d.budget.mu.Unlock()
	d.router.RestoreRoutes(st.Routes)
	d.storage.RestoreGenerations(st.Generations)
	d.audit.Restore(st.AuditEvents)
	if recoveredFromBackup {
		d.audit.Record(AuditEvent{
			Type:   "state_recovered_from_backup",
			Detail: fmt.Sprintf("recovered from %s", path+".bak"),
		})
	}

	pool := d.WorkerPool()
	pool.mu.Lock()
	pool.nodes = make(map[string]WorkerNode, len(st.WorkerNodes))
	for _, node := range st.WorkerNodes {
		if strings.TrimSpace(node.ID) == "" {
			continue
		}
		pool.nodes[node.ID] = node
	}
	pool.mu.Unlock()

	d.metaMu.Lock()
	d.appMeta = make(map[string]AppMeta, len(st.AppMeta))
	for k, v := range st.AppMeta {
		d.appMeta[k] = v
	}
	d.tokensMu.Lock()
	d.tokens = make(map[string]TokenRecord, len(st.Tokens))
	for k, v := range st.Tokens {
		d.tokens[k] = v
	}
	d.tokensMu.Unlock()
	d.cloudMu.Lock()
	d.cloudLink = st.CloudLink
	d.cloudMu.Unlock()
	d.bindingsMu.Lock()
	d.bindings = make(map[string]RepoBinding, len(st.Bindings))
	for k, v := range st.Bindings {
		d.bindings[k] = v
	}
	d.bindingsMu.Unlock()
	d.instMu.Lock()
	d.installations = make(map[string]AppInstallation, len(st.Installations))
	for k, v := range st.Installations {
		d.installations[k] = v
	}
	d.instMu.Unlock()
	d.snapshots = make(map[string]*SnapshotMetadata, len(st.Snapshots))
	for k, v := range st.Snapshots {
		if v == nil {
			continue
		}
		cp := *v
		d.snapshots[k] = &cp
	}
	d.metaMu.Unlock()

	if info, err := os.Stat(path); err == nil {
		d.stateMtime = info.ModTime()
	}
	return nil
}

// SetStateKey seals AppMeta.Env values at rest (AES-256-GCM) in state.json.
// With no key, env persists plaintext — fine for self-host dev, required for
// multi-tenant installs. The live map keeps plaintext; only persisted bytes
// are sealed.
func (d *Daemon) SetStateKey(passphrase string) {
	d.stateKey = deriveStateKey(passphrase)
}

func (d *Daemon) SaveState(path string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.metaMu.RLock()
	metaCopy := make(map[string]AppMeta, len(d.appMeta))
	for k, v := range d.appMeta {
		metaCopy[k] = v
	}
	snapCopy := make(map[string]*SnapshotMetadata, len(d.snapshots))
	for k, v := range d.snapshots {
		if v == nil {
			continue
		}
		cp := *v
		snapCopy[k] = &cp
	}
	d.metaMu.RUnlock()

	d.budget.mu.RLock()
	orgQuotasCopy := make(map[string]float64, len(d.budget.orgQuotas))
	for k, v := range d.budget.orgQuotas {
		orgQuotasCopy[k] = v
	}
	d.budget.mu.RUnlock()

	d.bindingsMu.RLock()
	bindingsCopy := make(map[string]RepoBinding, len(d.bindings))
	for k, v := range d.bindings {
		bindingsCopy[k] = v
	}
	d.bindingsMu.RUnlock()
	d.instMu.Lock()
	instCopy := make(map[string]AppInstallation, len(d.installations))
	for k, v := range d.installations {
		instCopy[k] = v
	}
	d.instMu.Unlock()
	d.tokensMu.RLock()
	tokensCopy := make(map[string]TokenRecord, len(d.tokens))
	for k, v := range d.tokens {
		tokensCopy[k] = v
	}
	d.tokensMu.RUnlock()

	if d.stateKey != nil {
		for k, v := range metaCopy {
			sealed, err := sealEnvMap(d.stateKey, v.Env)
			if err != nil {
				return fmt.Errorf("seal env for %s/%s: %w", v.OrgID, v.AppName, err)
			}
			v.Env = sealed
			// Release spec snapshots duplicate Env — seal each one or
			// every env secret persists a second time in cleartext.
			// metaCopy is shallow: v.Releases aliases the live
			// d.appMeta map, so copy it before writing sealed specs
			// back or restarts would read enc:v1 blobs as env.
			if len(v.Releases) > 0 {
				rel := make(map[string]AppMeta, len(v.Releases))
				for rid, spec := range v.Releases {
					ssealed, err := sealEnvMap(d.stateKey, spec.Env)
					if err != nil {
						return fmt.Errorf("seal release %s env for %s/%s: %w", rid, v.OrgID, v.AppName, err)
					}
					spec.Env = ssealed
					rel[rid] = spec
				}
				v.Releases = rel
			}
			metaCopy[k] = v
		}
	}

	// External-write detection: another process sharing this state dir
	// (e.g. a second serve) silently clobbers our writes — and ours
	// theirs. Last-writer-wins is the semantic; the audit event makes it
	// loud instead of silent.
	if !d.stateMtime.IsZero() {
		if info, err := os.Stat(path); err == nil && info.ModTime().After(d.stateMtime) {
			d.audit.Record(AuditEvent{Type: "state_external_write",
				Detail: "state.json modified by another process since this daemon's last save"})
		}
	}

	alertChannelsCopy := d.alertChannels.snapshot()
	if d.stateKey != nil {
		for k, c := range alertChannelsCopy {
			if c.Secret == "" {
				continue
			}
			secret := c.Secret
			if len(secret) >= len(sealPrefix) && secret[:len(sealPrefix)] == sealPrefix {
				// Already sealed (e.g. restored then re-saved without an
				// unseal path) — re-seal with a fresh nonce like env.
				pv, err := unsealSecret(d.stateKey, secret)
				if err != nil {
					if !errors.Is(err, errNotSealedBlob) {
						return fmt.Errorf("seal alert channel secret for %s: %w", c.OrgID, err)
					}
				} else {
					secret = pv
				}
			}
			sealed, err := sealSecret(d.stateKey, []byte(secret))
			if err != nil {
				return fmt.Errorf("seal alert channel secret for %s: %w", c.OrgID, err)
			}
			c.Secret = sealed
			alertChannelsCopy[k] = c
		}
	}

	st := DaemonState{
		Seq:           d.seq,
		Budgets:       d.budget.SnapshotStates(),
		OrgQuotas:     orgQuotasCopy,
		Routes:        d.router.SnapshotRoutes(),
		Generations:   d.storage.SnapshotGenerations(),
		Snapshots:     snapCopy,
		AppMeta:       metaCopy,
		AuditEvents:   d.audit.Snapshot(),
		WorkerNodes:   d.WorkerPool().ListNodes(),
		Bindings:      bindingsCopy,
		Installations: instCopy,
		Tokens:        tokensCopy,
		CloudLink:     d.cloudLinkSnapshot(),
		Alerts:        d.alerts.Snapshot(),
		AlertChannels: alertChannelsCopy,
	}

	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode daemon state: %w", err)
	}
	if prev, err := os.ReadFile(path); err == nil {
		if err := writeFileAtomic(path+".bak", prev, 0o600); err != nil {
			return err
		}
	}
	_, hexSum, err := writeFileAtomicFromReader(path, bytes.NewReader(data), 0o600)
	if err != nil {
		return err
	}
	if info, err := os.Stat(path); err == nil {
		d.stateMtime = info.ModTime()
	}
	return writeFileAtomic(path+".sha256", []byte(hexSum+"\n"), 0o600)
}
