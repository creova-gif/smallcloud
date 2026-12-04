package daemon

import (
	"context"
	"errors"
	"math"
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
	RateUSDPerMReq float64       // inferred spend per million requests (EXP-G2)
	RateUSDPerGB   float64       // inferred spend per GiB egress (EXP-G2)
	FlushThreshold float64       // pending USD that triggers a RecordSpend
	FlushAfter     time.Duration // max age of pending spend before flush
	StaleBound     time.Duration // lastMeterTick age that flags metering_stale
}

// UsageDelta is one app's counter movement since the last sample (EXP-G2).
// Sources report counters; meterTick prices them into USD via the rate card.
type UsageDelta struct {
	OrgID        string
	AppName      string
	Requests     int64
	BytesOut     int64
	Errors       int64 // 5xx responses observed in the sample window
	RuntimeHours float64
}

// UsageSource is the pluggable metering signal seam the EXP-G doc promised.
// Sample returns deltas observed since the last call.
type UsageSource interface {
	Sample(ctx context.Context, routes []RouteEntry) []UsageDelta
}

// DefaultMeteringConfig derives the rate card from the $5/app-mo price
// point (~$0.006944/app-hour at full-month runtime); SMALLCLOUD_USD_PER_APP_HOUR
// overrides.
func DefaultMeteringConfig() MeteringConfig {
	cfg := MeteringConfig{
		Interval:       time.Minute,
		RateUSDPerHour: 5.0 / 720.0,
		RateUSDPerMReq: 0.10,
		RateUSDPerGB:   0.10,
		FlushThreshold: 0.01,
		FlushAfter:     15 * time.Minute,
		StaleBound:     5 * time.Minute,
	}
	if raw := os.Getenv("SMALLCLOUD_USD_PER_APP_HOUR"); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 && !math.IsInf(v, 0) && !math.IsNaN(v) {
			cfg.RateUSDPerHour = v
		}
	}
	if raw := os.Getenv("SMALLCLOUD_USD_PER_MREQ"); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 0 && !math.IsInf(v, 0) && !math.IsNaN(v) {
			cfg.RateUSDPerMReq = v
		}
	}
	if raw := os.Getenv("SMALLCLOUD_USD_PER_GB"); raw != "" {
		if v, err := strconv.ParseFloat(raw, 64); err == nil && v >= 0 && !math.IsInf(v, 0) && !math.IsNaN(v) {
			cfg.RateUSDPerGB = v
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
	requests  int64
	bytesOut  int64
	errors    int64
	lastFlush time.Time
}

// runtimeSource is the EXP-G Phase-1 signal as a UsageSource: runtime-hours
// for every app whose active release reports Running.
type runtimeSource struct {
	d             *Daemon
	intervalHours float64
}

func (s runtimeSource) Sample(_ context.Context, routes []RouteEntry) []UsageDelta {
	rt := s.d.Runtime()
	if rt == nil {
		return nil
	}
	var out []UsageDelta
	for _, route := range routes {
		if route.Halted || route.ActiveReleaseID == "" {
			continue
		}
		running, err := rt.Running(context.Background(), route.OrgID, route.AppName, route.ActiveReleaseID)
		if err != nil || !running {
			continue
		}
		out = append(out, UsageDelta{OrgID: route.OrgID, AppName: route.AppName,
			RuntimeHours: s.intervalHours})
	}
	return out
}

func newRuntimeSource(d *Daemon, cfg MeteringConfig) runtimeSource {
	return runtimeSource{d: d, intervalHours: cfg.Interval.Hours()}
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
	// Monthly budgets roll over lazily here — RecordSpend alone never
	// advances BillingMonth, so without this an app that hit its cap
	// stays halted forever and OrgSummary inflates across months.
	d.RolloverAll(now)
	routeMap := d.router.SnapshotRoutes()
	routes := make([]RouteEntry, 0, len(routeMap))
	for _, r := range routeMap {
		routes = append(routes, *r)
	}
	sources := []UsageSource{newRuntimeSource(d, cfg)}
	if al := d.accessLogSrc.Load(); al != nil {
		sources = append(sources, al)
	}
	ctx := context.Background()
	for _, src := range sources {
		for _, delta := range src.Sample(ctx, routes) {
			usd := delta.RuntimeHours*cfg.RateUSDPerHour +
				float64(delta.Requests)*cfg.RateUSDPerMReq/1e6 +
				float64(delta.BytesOut)*cfg.RateUSDPerGB/(1<<30)
			if usd == 0 && delta.Requests == 0 && delta.BytesOut == 0 && delta.Errors == 0 {
				continue
			}
			key := tenantKey(delta.OrgID, delta.AppName)
			// meterFlushMu serializes the whole accumulate → record →
			// restore sequence against flushMetering: without it a
			// shutdown drain can swap meterLedger out between the zero
			// and the restore, silently dropping pending spend.
			d.meterFlushMu.Lock()
			d.meterMu.Lock()
			if d.meterLedger == nil {
				d.meterLedger = make(map[string]*meterLedger)
			}
			l, ok := d.meterLedger[key]
			if !ok {
				l = &meterLedger{lastFlush: now}
				d.meterLedger[key] = l
			}
			l.pending += usd
			l.requests += delta.Requests
			l.bytesOut += delta.BytesOut
			l.errors += delta.Errors
			due := l.pending >= cfg.FlushThreshold || now.Sub(l.lastFlush) >= cfg.FlushAfter
			var pending float64
			var reqs, bytes, errs int64
			if due {
				pending = l.pending
				reqs, bytes, errs = l.requests, l.bytesOut, l.errors
				l.pending = 0
				l.lastFlush = now
			}
			d.meterMu.Unlock()
			if due && pending > 0 {
				// Budget errors still applied the spend — the breaker
				// callback owns the halt. Any other error means the ledger
				// write failed, so restore pending and let a later tick
				// retry rather than silently dropping accrued spend. `l`
				// is still the live entry: flushMetering cannot swap the
				// map while meterFlushMu is held.
				if _, err := d.RecordSpend(delta.OrgID, delta.AppName, pending); err == nil || errors.Is(err, ErrBudgetExceeded) {
					d.audit.Record(AuditEvent{
						Type:    "meter_tick",
						OrgID:   delta.OrgID,
						AppName: delta.AppName,
						Detail: strconv.FormatFloat(pending, 'f', 4, 64) + " usd" +
							" reqs=" + strconv.FormatInt(reqs, 10) +
							" bytes=" + strconv.FormatInt(bytes, 10) +
							" errs=" + strconv.FormatInt(errs, 10),
					})
				} else {
					d.meterMu.Lock()
					l.pending += pending
					d.meterMu.Unlock()
				}
			}
			d.meterFlushMu.Unlock()
		}
	}
}

// FlushMetering forces pending spend into the ledger — exported for the
// serve shutdown path, which must drain before SaveState or the tail of
// the billing month is lost.
func (d *Daemon) FlushMetering() {
	d.flushMetering(time.Now().UTC())
}

// flushMetering forces all pending spend into the ledger — used on shutdown.
func (d *Daemon) flushMetering(now time.Time) {
	// Hold meterFlushMu for the whole drain so a concurrent meterTick
	// cannot zero pending and lose it to a RecordSpend that lands after
	// the map swap — ordering is now strictly serial.
	d.meterFlushMu.Lock()
	defer d.meterFlushMu.Unlock()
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
