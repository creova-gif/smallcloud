package daemon

import (
	"context"
	"fmt"
	"os"
	"sync"
)

// Edge read replicas P3b (docs/adr/016-edge-replica-failover-promotion.md):
// CP-arbitrated promotion of a shadow replica to writer. The CP
// assignments poll carries state=fenced|promoted + fence_token; this
// daemon flips its RO shadow into the RW primary — same restored DB,
// same port, same replica_url — then echoes the fence token on its
// wants report so CP can confirm and close the cycle.

// promoteAuditDedup bounds failure auditing to one edge_promote_failed
// per (app, fence) — the assignments poll repeats every 30s and an
// unaudited retry loop would flood the bounded audit log.
type promoteAuditDedup struct {
	mu   sync.Mutex
	seen map[string]string // tenantKey -> fence token already audited
}

func (d *Daemon) promoteAuditSeen(key, fence string) bool {
	d.promoteAudit.mu.Lock()
	defer d.promoteAudit.mu.Unlock()
	if d.promoteAudit.seen == nil {
		d.promoteAudit.seen = make(map[string]string)
	}
	if d.promoteAudit.seen[key] == fence {
		return true
	}
	d.promoteAudit.seen[key] = fence
	return false
}

func (d *Daemon) promoteAuditClear(key string) {
	d.promoteAudit.mu.Lock()
	delete(d.promoteAudit.seen, key)
	d.promoteAudit.mu.Unlock()
}

// maybePromoteShadow handles one fenced/promoted assignment row. Only
// a live shadow meta on this daemon can promote — anything else means
// the row isn't ours to act on (CP only sends a daemon its own
// replica rows, but a stale local meta must never seize write
// authority).
func (d *Daemon) maybePromoteShadow(ctx context.Context, a cpReplicaAssignment, meta AppMeta, exists bool) {
	key := tenantKey(a.Org, a.App)
	if !exists || !meta.Shadow || meta.Promoted {
		return
	}
	if err := d.promoteShadow(ctx, a, meta); err != nil {
		// Restore RO service before reporting — a halted replica that
		// failed mid-flip must not stay dark while CP retries.
		d.restartEdgeReplica(a.Org, a.App, meta, "edge-"+shortSHA(meta.CommitSHA))
		if !d.promoteAuditSeen(key, a.FenceToken) {
			d.audit.Record(AuditEvent{Type: "edge_promote_failed", OrgID: a.Org, AppName: a.App,
				Detail: "fence=" + a.FenceToken + " error=" + err.Error()})
		}
		return
	}
	d.promoteAuditClear(key)
}

// promoteShadow executes the ADR-016 flip: halt the RO replica,
// restart the same build RW on the same port against the restored DB,
// point litestream replicate at it, take the route when a domain was
// declared, then flip the meta so the wants report carries the fence
// token CP confirms on.
func (d *Daemon) promoteShadow(ctx context.Context, a cpReplicaAssignment, meta AppMeta) error {
	key := tenantKey(a.Org, a.App)
	s := d.edgeReplicas()
	if s == nil {
		return fmt.Errorf("edge replica supervisor unavailable")
	}
	e := s.Halt(key)
	if e == nil {
		return fmt.Errorf("no shadow replica entry")
	}
	dbPath := e.dbPath
	if dbPath == "" {
		return fmt.Errorf("shadow has no restored db path")
	}
	if fi, err := os.Stat(dbPath); err != nil || fi.IsDir() || fi.Size() == 0 {
		return fmt.Errorf("restored db missing or empty at %s", dbPath)
	}

	releaseID := "promoted-" + shortSHA(a.SHA)
	rt := d.Runtime()
	upstream, err := rt.Start(ctx, ContainerSpec{
		OrgID:          a.Org,
		AppName:        a.App,
		ReleaseID:      releaseID,
		AppDir:         meta.AppDir,
		Port:           e.port,
		CPUMillicores:  meta.CPUMillicores,
		MemoryMB:       meta.MemoryMB,
		SQLitePath:     meta.SQLitePath,
		SQLiteHostPath: dbPath,
		Healthcheck:    meta.Healthcheck,
		Env:            d.containerEnv(a.Org, a.App, meta.Env),
	})
	if err != nil {
		return fmt.Errorf("start promoted container: %w", err)
	}

	// The promoted DB becomes the replication source of truth — same
	// replica_url the shadow was restoring from (ADR-016). The fenced
	// primary's own replicate child is stopped by its demotion.
	if r := d.replicas(); r != nil && meta.ReplicaURL != "" {
		safeURL, err := d.secureReplicaURL(a.Org, a.App, meta.ReplicaURL)
		if err != nil {
			return fmt.Errorf("replica url rejected: %w", err)
		}
		access, secret := d.managedCredsFor(a.Org, a.App, safeURL)
		r.Start(key, ReplicaSpec{
			DBPath:     dbPath,
			ReplicaURL: safeURL,
			SyncMs:     meta.SyncMs,
			AccessKey:  access,
			SecretKey:  secret,
		})
	}

	// Route only when the spec carried a domain AND no other local app
	// already claims it — a duplicate site address would make Caddy
	// reject the whole table (same first-claim-wins rule as Deploy).
	routeNote := ""
	if meta.Domain != "" {
		conflict := false
		d.metaMu.RLock()
		for k, m := range d.appMeta {
			if k != key && m.Domain == meta.Domain {
				conflict = true
				break
			}
		}
		d.metaMu.RUnlock()
		if conflict {
			routeNote = " route_skipped=domain_conflict"
		} else if _, err := d.router.SwapRoute(a.Org, a.App, meta.Domain, releaseID, upstream); err != nil {
			routeNote = " route_failed=" + err.Error()
		}
	}

	// The promoted node becomes the writer — it must carry the same
	// budget hard stop the primary enforced (per-daemon tracker; the
	// shadow never had an entry). Specs deployed before the fields
	// existed promote with no cap — audited, never silently unlimited.
	if meta.MaxMonthlyUSD > 0 {
		if err := d.budget.RegisterApp(a.Org, a.App, meta.MaxMonthlyUSD, meta.AlertAtPct); err != nil {
			routeNote += " budget_register_failed=" + err.Error()
		}
	} else {
		routeNote += " budget_missing"
	}

	d.metaMu.Lock()
	m, ok := d.appMeta[key]
	if !ok || !m.Shadow {
		d.metaMu.Unlock()
		return fmt.Errorf("shadow meta vanished mid-promote")
	}
	m.Shadow = false
	m.Promoted = true
	m.PromoteFence = a.FenceToken
	m.PromotedDBPath = dbPath
	// Advertise where peers should steer this app's traffic (ADR-017):
	// the public edge when configured, else this node's loopback
	// upstream — correct only for same-host/LAN deployments.
	m.SteerAddr = d.steerAddrFor(upstream)
	m.Repo = firstNonEmpty(m.Repo, a.Repo)
	m.CommitSHA = a.SHA
	if m.Releases == nil {
		m.Releases = make(map[string]AppMeta)
	}
	spec := m
	spec.Releases = nil
	m.Releases[releaseID] = spec
	d.appMeta[key] = m
	d.metaMu.Unlock()

	d.audit.Record(AuditEvent{Type: "edge_promoted", OrgID: a.Org, AppName: a.App,
		Detail: fmt.Sprintf("fence=%s sha=%s upstream=%s%s", a.FenceToken, a.SHA, upstream, routeNote)})
	d.persistNow()
	// Confirm the fence now — the want carrying PromoteFence is what
	// CP matches to close the cycle; waiting for the 2-minute wants
	// tick would leave the row open (and the receipt unwritten) far
	// longer than the failover itself took (ADR-016).
	d.reportReplicasNow()
	return nil
}

// demotedDBPath resolves where a demoted primary's forensic copy
// lives: the promoted edge path when the node was itself promoted,
// else the ordinary hostdata path.
func (d *Daemon) demotedDBPath(orgID, appName string, meta AppMeta) string {
	if meta.PromotedDBPath != "" {
		return meta.PromotedDBPath
	}
	return d.resolveHostSQLitePath(orgID, appName, meta.SQLitePath)
}
