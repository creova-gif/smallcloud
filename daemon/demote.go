package daemon

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Edge read replicas P3b (docs/adr/016-edge-replica-failover-promotion.md):
// primary-side demotion. CP fences the app's assignment and orders the
// previous primary to stop writes — via the assignments poll's
// demotions list or the tunnel fast-path POST /v1/internal/demote.
// A demoted node never resumes writes: meta.Demoted is sticky across
// restarts and every reconcile path honors it.

// applyReplicaDemotion executes one CP demotion directive. Idempotent:
// an already-demoted meta returns early — the wants report it already
// fired is the ack CP waits for.
func (d *Daemon) applyReplicaDemotion(ctx context.Context, dm cpReplicaDemotion) {
	if dm.Org == "" || dm.App == "" {
		return
	}
	key := tenantKey(dm.Org, dm.App)
	d.metaMu.RLock()
	meta, exists := d.appMeta[key]
	d.metaMu.RUnlock()
	if !exists {
		return
	}
	if meta.Demoted {
		// Already fenced — the only meaningful repeat is a steer
		// directive carrying the promoted writer's address (the fast
		// demote usually lands before CP knows it; ADR-017).
		if validSteerAddr(dm.SteerAddr) {
			d.applyReplicaSteer(cpSteer{Org: dm.Org, App: dm.App, SteerAddr: dm.SteerAddr})
		}
		return
	}

	// Stop every writer path before touching data: route first so no
	// new traffic is admitted, then both release containers, then the
	// replication child. Order matters — a container stopped after
	// litestream could still take a write the replica never sees.
	// P3c (ADR-017): when CP supplied a steer target the route is kept
	// and repointed at the promoted writer — the domain keeps serving
	// through the failover instead of going dark.
	route, hasRoute := d.router.GetRoute(dm.Org, dm.App)
	rt := d.Runtime()
	steerAddr := ""
	if hasRoute {
		if validSteerAddr(dm.SteerAddr) {
			if err := d.router.SteerRoute(dm.Org, dm.App, dm.SteerAddr); err == nil {
				steerAddr = dm.SteerAddr
			}
		}
		if steerAddr == "" {
			d.router.DeleteRoute(dm.Org, dm.App)
		}
		for _, pair := range [][2]string{
			{route.ActiveReleaseID, route.ActiveUpstream},
			{route.StandbyReleaseID, route.StandbyUpstream},
		} {
			if pair[0] != "" {
				_ = rt.Stop(ctx, dm.Org, dm.App, pair[0])
			}
		}
	}
	// A promoted meta's writer container is named promoted-<sha> and
	// may not appear in the route pairs: promote's SwapRoute can fail
	// (unreachable Caddy admin) leaving no route while the RW
	// container keeps running. Stop it by derivation or the demoted
	// node keeps a zombie writer that also collides with the next
	// failback's container name (observed on staging).
	if meta.Promoted && meta.CommitSHA != "" {
		_ = rt.Stop(ctx, dm.Org, dm.App, "promoted-"+shortSHA(meta.CommitSHA))
	}
	// Defensive: a demoted node is never a replica of anything. A
	// promoted meta's halted edge entry shares its DB path with the
	// live writer — Release keeps the file; Remove would delete it.
	d.stopReplica(dm.Org, dm.App)
	if s := d.edgeReplicas(); s != nil {
		key := tenantKey(dm.Org, dm.App)
		if meta.Promoted {
			s.Release(key)
		} else {
			s.Remove(key)
		}
	}

	restoreNote := d.restoreDemotedDB(dm.Org, dm.App, meta)

	d.metaMu.Lock()
	m, ok := d.appMeta[key]
	if !ok {
		d.metaMu.Unlock()
		return
	}
	m.Demoted = true
	m.DemoteFence = dm.FenceToken
	d.appMeta[key] = m
	d.metaMu.Unlock()

	d.audit.Record(AuditEvent{Type: "edge_demoted", OrgID: dm.Org, AppName: dm.App,
		Detail: fmt.Sprintf("fence=%s steer=%s%s", dm.FenceToken, steerAddr, restoreNote)})
	d.persistNow()
	// Ack immediately — CP closes the fence cycle and writes the
	// failover receipt on this report, not on the next 2-minute tick.
	d.reportReplicasNow()
}

// restoreDemotedDB best-effort refreshes the demoted node's local DB
// copy from the replica_url so a future failback starts current. It
// runs after the writer and replicate child are stopped; failure is
// audited in the demotion detail, never fatal — the node's value is
// that it stopped writing, not that its copy is fresh.
func (d *Daemon) restoreDemotedDB(orgID, appName string, meta AppMeta) string {
	if meta.ReplicaURL == "" {
		return ""
	}
	bin := strings.TrimSpace(os.Getenv("SMALLCLOUD_LITESTREAM_BIN"))
	if bin == "" {
		p, err := exec.LookPath("litestream")
		if err != nil {
			return " restore=skipped:no_binary"
		}
		bin = p
	}
	dir := d.stateDir.Load()
	if dir == nil {
		return " restore=skipped:no_state_dir"
	}
	db := d.demotedDBPath(orgID, appName, meta)
	if db == "" {
		return " restore=skipped:no_db_path"
	}
	safeURL, err := d.secureReplicaURL(orgID, appName, meta.ReplicaURL)
	if err != nil {
		return " restore=skipped:url_rejected"
	}
	access, secret := d.managedCredsFor(orgID, appName, meta.ReplicaURL)
	// Render the restore config fresh — the supervisor's yml is gone by
	// now (demotion stopped replication with Remove), and depending on
	// supervisor state would make the restore order-sensitive.
	ymlPath := filepath.Join(*dir, "litestream", tenantKey(orgID, appName)+".yml")
	if err := os.MkdirAll(filepath.Dir(ymlPath), 0o755); err != nil {
		return " restore=skipped:yml_dir"
	}
	spec := ReplicaSpec{DBPath: db, ReplicaURL: safeURL, SyncMs: meta.SyncMs,
		AccessKey: access, SecretKey: secret}
	if err := os.WriteFile(ymlPath, []byte(renderLitestreamYML(spec)), 0o600); err != nil {
		return " restore=skipped:yml_write"
	}
	tmp := db + ".restored"
	_ = os.Remove(tmp)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	// Same positional-arg contract as the replica restore loop:
	// litestream resolves db + replica creds from the rendered yml.
	cmd := exec.CommandContext(ctx, bin, "restore", "-config", ymlPath, "-o", tmp, db)
	out, err := cmd.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if len(detail) > 120 {
			detail = detail[:120]
		}
		return fmt.Sprintf(" restore=failed:%v %s", err, detail)
	}
	// Replace the local copy atomically and drop stale WAL siblings —
	// the restored file is a complete checkpoint, old -wal/-shm state
	// must not survive onto it.
	_ = os.Remove(db + "-wal")
	_ = os.Remove(db + "-shm")
	if err := os.Rename(tmp, db); err != nil {
		return " restore=swap_failed:" + err.Error()
	}
	return " restore=ok"
}

// handleInternalDemote is the tunnel fast-path for CP's demotion
// directive (ADR-016): same effect as a poll-carried demotions row,
// reaching a live-but-partitioned primary in milliseconds instead of
// a poll interval. Org-scoped like deploy-spec — the relay token's
// scope is enforced by the shared authorize path.
func (d *Daemon) handleInternalDemote(w http.ResponseWriter, r *http.Request) {
	orgID := r.URL.Query().Get("org_id")
	if orgID == "" {
		orgID = r.URL.Query().Get("org")
	}
	appName := r.URL.Query().Get("app_name")
	if appName == "" {
		appName = r.URL.Query().Get("app")
	}
	fence := r.URL.Query().Get("fence_token")
	steer := r.URL.Query().Get("steer_addr")
	// CP sends the directive as JSON — decode whenever a body is
	// present so fence_token is picked up even when org/app ride the
	// query string. decodeJSONBody errors are fatal only when nothing
	// else supplied the fields.
	if r.Body != nil && r.ContentLength != 0 {
		var body struct {
			OrgID     string `json:"org_id"`
			AppName   string `json:"app_name"`
			FenceTok  string `json:"fence_token"`
			SteerAddr string `json:"steer_addr"`
		}
		if !decodeJSONBody(w, r, &body) {
			return // decodeJSONBody already wrote the error
		}
		if orgID == "" {
			orgID = body.OrgID
		}
		if appName == "" {
			appName = body.AppName
		}
		if fence == "" {
			fence = body.FenceTok
		}
		if steer == "" {
			steer = body.SteerAddr
		}
	}
	if err := validateTenantSlugs(orgID, appName); err != nil {
		writeHTTPError(w, http.StatusBadRequest, "org and app required")
		return
	}
	d.applyReplicaDemotion(r.Context(), cpReplicaDemotion{Org: orgID, App: appName, FenceToken: fence, SteerAddr: steer})
	writeHTTPJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
