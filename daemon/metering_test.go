package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func testMeterCfg() MeteringConfig {
	return MeteringConfig{
		Interval:       time.Minute,
		RateUSDPerHour: 0.01, // $0.0001667/tick
		FlushThreshold: 0.01,
		FlushAfter:     15 * time.Minute,
		StaleBound:     5 * time.Minute,
	}
}

func TestMeterTickAccumulatesAndFlushes(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	cfg := testMeterCfg()
	d.meterCfg.Store(&cfg)

	// First tick accrues pending ($0.000167 < $0.01 threshold → no flush).
	now := time.Now().UTC()
	d.meterTick(cfg, now)
	st, _ := d.budget.State("org-alpha", "micro-crm")
	if st.CurrentUSD != 0 {
		t.Fatalf("flushed below threshold: %v", st.CurrentUSD)
	}

	// Enough ticks to cross the threshold.
	for i := 0; i < 70; i++ {
		d.meterTick(cfg, now.Add(time.Duration(i)*time.Minute))
	}
	st, _ = d.budget.State("org-alpha", "micro-crm")
	if st.CurrentUSD <= 0 {
		t.Fatal("expected RecordSpend to fire past the flush threshold")
	}
	if got := d.meterLedger[tenantKey("org-alpha", "micro-crm")].pending; got > cfg.FlushThreshold {
		t.Fatalf("ledger not drained after flush: %v", got)
	}
}

func TestMeterTickSkipsHaltedAndDead(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	cfg := testMeterCfg()
	d.meterCfg.Store(&cfg)
	cfg.FlushThreshold = 0.0001

	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	d.router.HaltRoute("org-alpha", "micro-crm")
	d.meterTick(cfg, time.Now().UTC())
	if got := d.meterLedger[tenantKey("org-alpha", "micro-crm")]; got != nil && got.pending > 0 {
		t.Fatalf("halted route accrued spend: %v", got.pending)
	}
}

func TestFlushMeteringDrainsOnShutdown(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	cfg := testMeterCfg()
	d.meterCfg.Store(&cfg)
	d.meterTick(cfg, time.Now().UTC())
	d.flushMetering(time.Now().UTC())
	st, _ := d.budget.State("org-alpha", "micro-crm")
	if st.CurrentUSD <= 0 {
		t.Fatal("shutdown flush did not record pending spend")
	}
	if len(d.meterLedger) != 0 {
		t.Fatal("ledger not empty after flush")
	}
}

func TestMeteringStale(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if !d.MeteringStale() {
		t.Fatal("expected stale before metering starts")
	}
	cfg := testMeterCfg()
	d.meterCfg.Store(&cfg)
	d.meterTick(cfg, time.Now().UTC())
	if d.MeteringStale() {
		t.Fatal("expected fresh after a tick")
	}
	d.lastMeterTick.Store(time.Now().Add(-10 * time.Minute).UnixNano())
	if !d.MeteringStale() {
		t.Fatal("expected stale past the bound")
	}
}

func TestRolloverPrematureRejected(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	future := time.Now().UTC().AddDate(0, 2, 0).Format(time.RFC3339)

	body, _ := json.Marshal(map[string]any{"timestamp": future})
	req := httptest.NewRequest("POST", "/v1/rollover", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	d.Handler().ServeHTTP(rec, req)
	if rec.Code != 409 {
		t.Fatalf("expected 409 ROLLOVER_PREMATURE, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "ROLLOVER_PREMATURE") {
		t.Fatalf("missing code in body: %s", rec.Body.String())
	}

	body, _ = json.Marshal(map[string]any{"timestamp": future, "force": true})
	req = httptest.NewRequest("POST", "/v1/rollover", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	d.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected forced rollover to succeed, got %d: %s", rec.Code, rec.Body.String())
	}
	found := false
	for _, e := range d.audit.Snapshot() {
		if e.Type == "rollover_forced" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected rollover_forced audit event")
	}
}

func TestMeterManualAdjustmentBounds(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	body, _ := json.Marshal(map[string]any{
		"org_id": "org-alpha", "app_name": "micro-crm", "delta_usd": 5000.0,
	})
	req := httptest.NewRequest("POST", "/v1/meter", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	d.Handler().ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("expected 400 for out-of-bounds adjustment, got %d", rec.Code)
	}

	body, _ = json.Marshal(map[string]any{
		"org_id": "org-alpha", "app_name": "micro-crm", "delta_usd": 0.50,
	})
	req = httptest.NewRequest("POST", "/v1/meter", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	d.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 for bounded adjustment, got %d: %s", rec.Code, rec.Body.String())
	}
	found := false
	for _, e := range d.audit.List("org-alpha", "micro-crm", 50) {
		if e.Type == "meter_manual" && strings.Contains(e.Detail, "0.5") {
			found = true
		}
	}
	if !found {
		t.Fatal("expected meter_manual audit event")
	}
}

func TestStatusReportsMeteringStale(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	st, err := d.Status("org-alpha", "micro-crm")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if !st.MeteringStale {
		t.Fatal("expected metering_stale before loop starts")
	}
	cfg := testMeterCfg()
	d.meterCfg.Store(&cfg)
	d.meterTick(cfg, time.Now().UTC())
	st, _ = d.Status("org-alpha", "micro-crm")
	if st.MeteringStale {
		t.Fatal("expected metering_stale=false after a tick")
	}
	fmt.Println("stale flag transitions verified")
}

func TestRolloverPastMonthRejected(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	past := time.Now().UTC().AddDate(0, -3, 0).Format(time.RFC3339)

	body, _ := json.Marshal(map[string]any{"timestamp": past})
	req := httptest.NewRequest("POST", "/v1/rollover", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	d.Handler().ServeHTTP(rec, req)
	if rec.Code != 409 {
		t.Fatalf("expected 409 for past-month rollover without force, got %d: %s", rec.Code, rec.Body.String())
	}

	body, _ = json.Marshal(map[string]any{"timestamp": past, "force": true})
	req = httptest.NewRequest("POST", "/v1/rollover", bytes.NewReader(body))
	rec = httptest.NewRecorder()
	d.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("forced past rollover failed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestMeterTickRestoresPendingOnSpendFailure(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	cfg := testMeterCfg()
	cfg.FlushThreshold = 0.0001 // first tick is due
	d.meterCfg.Store(&cfg)

	origBudget := d.budget
	// A tracker with no registered apps makes RecordSpend fail — the
	// pending spend must be restored, not dropped.
	d.budget = NewBudgetTracker(func(string, string) {})
	d.meterTick(cfg, time.Now().UTC())
	key := tenantKey("org-alpha", "micro-crm")
	l := d.meterLedger[key]
	if l == nil || l.pending <= 0 {
		t.Fatalf("pending spend lost on RecordSpend failure: %+v", l)
	}

	// With the real tracker back, the next tick flushes the restored spend.
	d.budget = origBudget
	d.meterTick(cfg, time.Now().UTC().Add(time.Minute))
	st, _ := d.budget.State("org-alpha", "micro-crm")
	if st.CurrentUSD <= 0 {
		t.Fatal("restored pending spend never flushed")
	}
}

func TestMeterTickPendingSurvivesShutdownFlush(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	cfg := testMeterCfg()
	cfg.FlushThreshold = 0.0001 // first tick is due
	d.meterCfg.Store(&cfg)

	origBudget := d.budget
	d.budget = NewBudgetTracker(func(string, string) {}) // RecordSpend fails
	d.meterTick(cfg, time.Now().UTC())
	d.budget = origBudget

	// The shutdown drain must pick up spend restored after a failed flush.
	d.FlushMetering()
	st, _ := d.budget.State("org-alpha", "micro-crm")
	if st.CurrentUSD <= 0 {
		t.Fatal("shutdown flush lost pending spend restored after RecordSpend failure")
	}
	if len(d.meterLedger) != 0 {
		t.Fatal("ledger not empty after shutdown flush")
	}
}

func TestMeterTickConcurrentShutdownFlush(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	cfg := testMeterCfg()
	cfg.FlushThreshold = 0.0001 // every tick is due → exercises record/restore
	d.meterCfg.Store(&cfg)

	// Failing tracker keeps every tick on the restore path while
	// flushMetering drains concurrently — the race detector watches
	// l.pending access, and the final tick proves spend still lands.
	origBudget := d.budget
	d.budget = NewBudgetTracker(func(string, string) {})

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			d.meterTick(cfg, time.Now().UTC())
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			d.flushMetering(time.Now().UTC())
		}
	}()
	wg.Wait()

	d.budget = origBudget
	d.meterTick(cfg, time.Now().UTC())
	st, _ := d.budget.State("org-alpha", "micro-crm")
	if st.CurrentUSD <= 0 {
		t.Fatal("concurrent shutdown flush lost pending spend")
	}
}

func TestMeterTickBudgetExceededAuditsSpend(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	cfg := testMeterCfg()
	cfg.FlushThreshold = 0.0001
	d.meterCfg.Store(&cfg)
	if _, err := d.budget.SetMaxBudget("org-alpha", "micro-crm", 0.00001); err != nil {
		t.Fatalf("set max budget: %v", err)
	}

	d.meterTick(cfg, time.Now().UTC())
	st, _ := d.budget.State("org-alpha", "micro-crm")
	if st.CurrentUSD <= 0 {
		t.Fatal("cap-crossing spend was not applied")
	}
	key := tenantKey("org-alpha", "micro-crm")
	if l := d.meterLedger[key]; l != nil && l.pending > 0 {
		t.Fatalf("spend applied but pending not cleared: %v", l.pending)
	}
	found := false
	for _, e := range d.audit.List("org-alpha", "micro-crm", 50) {
		if e.Type == "meter_tick" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected meter_tick audit event even when the breaker trips")
	}
}
