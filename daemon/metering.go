package daemon

import (
	"context"
	"os"
	"strconv"
	"time"
)

// MeteringConfig bounds the daemon-owned metering loop (EXP-G). The daemon
// is the only writer of inferred spend — /v1/meter delta_usd survives only
// as an audit-tagged manual adjustment.
type MeteringConfig struct {
	Interval       time.Duration // tick cadence
	RateUSDPerHour float64       // inferred spend rate while a release runs
	FlushThreshold float64       // pending USD that triggers a RecordSpend
	FlushAfter     time.Duration // max age of pending spend before flush
	StaleBound     time.Duration // lastMeterTick age that flags metering_stale
}

// DefaultMeteringConfig derives the rate card from the $5/app-mo price
// point (~$0.006944/app-hour at full-month runtime); SMALLCLOUD_USD_PER_APP_HOUR
// overrides.
func DefaultMeteringConfig() MeteringConfig {
	cfg := MeteringConfig{
		Interval:       time.Minute,
		RateUSDPerHour: 5.0 / 720.0,
		FlushThreshold: 0.01,
		FlushAfter:     15 * time.Minute,
		StaleBound:     5 * time.Minute,
	}
	if raw := os.Getenv("SMALLCLOUD_USD_PER_APP_HOUR"); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 {
			cfg.RateUSDPerHour = v
		}
	}
	if raw := os.Getenv("SMALLCLOUD_METER_INTERVAL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			cfg.Interval = d
		}
	}
	return cfg
}

type meterLedger struct {
	pending   float64
	lastFlush time.Time
}

// StartMetering runs the aggregation loop until ctx cancels. Called from
// serve mode after LoadState (state must exist before spend records persist).
func (d *Daemon) StartMetering(ctx context.Context) {
	cfg := DefaultMeteringConfig()
	d.meterCfg.Store(&cfg)
	d.meterTick(cfg, time.Now().UTC())
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			d.flushMetering(time.Now().UTC())
			return
		case now := <-ticker.C:
			d.meterTick(cfg, now.UTC())
		}
	}
}

// meterTick credits runtime-hours for every app whose active release reports
// Running, then flushes pending spend past the threshold or age bound. The
// pending ledger keeps per-tick writes out of state.json.
func (d *Daemon) meterTick(cfg MeteringConfig, now time.Time) {
	d.lastMeterTick.Store(now.UnixNano())
	rt := d.Runtime()
	for _, route := range d.router.SnapshotRoutes() {
		if route.Halted || route.ActiveReleaseID == "" {
			continue
		}
		running, err := rt.Running(context.Background(), route.OrgID, route.AppName, route.ActiveReleaseID)
		if err != nil || !running {
			continue
		}
		key := tenantKey(route.OrgID, route.AppName)
		d.meterMu.Lock()
		if d.meterLedger == nil {
			d.meterLedger = make(map[string]*meterLedger)
		}
		l, ok := d.meterLedger[key]
		if !ok {
			l = &meterLedger{lastFlush: now}
			d.meterLedger[key] = l
		}
		l.pending += cfg.RateUSDPerHour * cfg.Interval.Hours()
		due := l.pending >= cfg.FlushThreshold || now.Sub(l.lastFlush) >= cfg.FlushAfter
		pending := l.pending
		if due {
			l.pending = 0
			l.lastFlush = now
		}
		d.meterMu.Unlock()
		if due && pending > 0 {
			// ErrBudgetExceeded is expected — the breaker callback owns the
			// halt; the spend still counted.
			if _, err := d.RecordSpend(route.OrgID, route.AppName, pending); err == nil {
				d.audit.Record(AuditEvent{
					Type:    "meter_tick",
					OrgID:   route.OrgID,
					AppName: route.AppName,
					Detail:  strconv.FormatFloat(pending, 'f', 4, 64) + " usd runtime-hours",
				})
			}
		}
	}
}

// flushMetering forces all pending spend into the ledger — used on shutdown.
func (d *Daemon) flushMetering(now time.Time) {
	d.meterMu.Lock()
	due := d.meterLedger
	d.meterLedger = nil
	d.meterMu.Unlock()
	for key, l := range due {
		if l == nil || l.pending <= 0 {
			continue
		}
		org, app := splitTenantKey(key)
		_, _ = d.RecordSpend(org, app, l.pending)
	}
	_ = now
}

// MeteringStale reports whether the last metering tick is beyond the
// staleness bound — fail-open + alarm is the declared mode (A8): the
// breaker still applies to recorded spend, staleness surfaces in status.
func (d *Daemon) MeteringStale() bool {
	cfg := d.meterCfg.Load()
	if cfg == nil {
		return true // metering never started
	}
	last := d.lastMeterTick.Load()
	if last == 0 {
		return true
	}
	return time.Since(time.Unix(0, last)) > cfg.StaleBound
}
