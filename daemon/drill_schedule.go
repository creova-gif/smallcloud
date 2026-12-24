package daemon

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// drillHistoryLimit bounds the persisted per-app receipt log. Receipts
// are small (~300B); 20 covers a month of daily scheduled drills.
const drillHistoryLimit = 20

// appendDrillHistory prepends a receipt (newest first) and caps the log,
// dropping the oldest entries first.
func appendDrillHistory(history []DrillReceipt, receipt DrillReceipt) []DrillReceipt {
	out := make([]DrillReceipt, 0, drillHistoryLimit)
	out = append(out, receipt)
	for _, r := range history {
		if len(out) >= drillHistoryLimit {
			break
		}
		out = append(out, r)
	}
	return out
}

// DrillScheduleFromEnv reads SMALLCLOUD_DRILL_INTERVAL — a Go duration
// (e.g. "24h") enabling the scheduled failover drill loop. Empty =
// disabled (drills stay manual via POST /v1/drill). A malformed or
// non-positive value is a startup error: silently ignoring a safety
// schedule is worse than refusing to boot.
func DrillScheduleFromEnv() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv("SMALLCLOUD_DRILL_INTERVAL"))
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("SMALLCLOUD_DRILL_INTERVAL must be a positive Go duration like 24h, got %q", raw)
	}
	return d, nil
}

// StartDrillScheduler runs a failover drill for every eligible app every
// interval until ctx is done. Opt-in via SMALLCLOUD_DRILL_INTERVAL —
// drills briefly stop the app's containers, so scheduling is an explicit
// operator decision, never a default.
func (d *Daemon) StartDrillScheduler(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.runScheduledDrills(ctx)
			}
		}
	}()
}

// scheduledDrillTargets lists tenant keys eligible for a scheduled drill:
// real apps only — shadow replicas have no route to drill, and apps
// without a replica would just produce ErrNoReplica noise.
func (d *Daemon) scheduledDrillTargets() []string {
	d.metaMu.RLock()
	defer d.metaMu.RUnlock()
	keys := make([]string, 0, len(d.appMeta))
	for k, m := range d.appMeta {
		if m.Shadow || m.ReplicaURL == "" {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (d *Daemon) runScheduledDrills(ctx context.Context) {
	for _, key := range d.scheduledDrillTargets() {
		if ctx.Err() != nil {
			return
		}
		orgID, appName, ok := strings.Cut(key, "/")
		if !ok {
			continue
		}
		_, _ = d.runDrill(ctx, orgID, appName, "scheduled")
	}
}

// WALSyncIntervalFromEnv reads SMALLCLOUD_WAL_SYNC_INTERVAL — the
// periodic SyncWAL cadence that keeps local snapshots fresh between
// deploys/rollbacks/halt events. Without it, drill receipts measure the
// age of the last deploy-time snapshot (or -1 when none exists, e.g. a
// promoted node whose live DB only appears via PromotedDBPath). Empty =
// event-driven syncs only. Same fail-loud contract as
// DrillScheduleFromEnv: a malformed safety cadence refuses startup.
func WALSyncIntervalFromEnv() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv("SMALLCLOUD_WAL_SYNC_INTERVAL"))
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("SMALLCLOUD_WAL_SYNC_INTERVAL must be a positive Go duration like 5m, got %q", raw)
	}
	return d, nil
}

// StartWALSyncScheduler runs SyncAllWAL every interval until ctx is
// done. Opt-in via SMALLCLOUD_WAL_SYNC_INTERVAL — each tick copies every
// app's sqlite file, so the cadence is an operator cost decision.
func (d *Daemon) StartWALSyncScheduler(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				d.runWALSyncAll(ctx)
			}
		}
	}()
}

func (d *Daemon) runWALSyncAll(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if _, err := d.SyncAllWAL(); err != nil {
		d.audit.Record(AuditEvent{Type: "wal_sync_failed", Detail: err.Error()})
	}
}
