package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func putAlertRule(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/alerts", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func listAlertRules(t *testing.T, h http.Handler, orgID string) []AlertStatus {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/alerts?org_id="+orgID, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list alerts: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Alerts []AlertStatus `json:"alerts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("list alerts: bad JSON: %v", err)
	}
	return out.Alerts
}

func TestAlertRuleLifecycle(t *testing.T) {
	d := newTestServerDaemon(t)
	h := d.HandlerWithAuth("")

	if err := d.Budget().RegisterApp("acme", "api", 100.0, 80.0); err != nil {
		t.Fatalf("register app: %v", err)
	}

	rec := putAlertRule(t, h, `{"org_id":"acme","app_name":"api","metric":"budget_spend_usd","op":"gte","threshold":50,"severity":"warning","enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put alert: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var rule AlertRule
	if err := json.Unmarshal(rec.Body.Bytes(), &rule); err != nil {
		t.Fatalf("bad rule JSON: %v", err)
	}
	if rule.ID == "" || rule.OrgID != "acme" {
		t.Fatalf("unexpected rule: %+v", rule)
	}

	rules := listAlertRules(t, h, "acme")
	if len(rules) != 1 || rules[0].Firing {
		t.Fatalf("expected 1 armed non-firing rule, got %+v", rules)
	}

	// Spend below threshold — still armed.
	if _, err := d.RecordSpend("acme", "api", 10.0); err != nil {
		t.Fatalf("record spend: %v", err)
	}
	if got := listAlertRules(t, h, "acme"); got[0].Firing {
		t.Fatal("rule fired below threshold")
	}

	// Cross the threshold — fires once, audits alert_fired.
	if _, err := d.RecordSpend("acme", "api", 45.0); err != nil {
		t.Fatalf("record spend: %v", err)
	}
	got := listAlertRules(t, h, "acme")
	if !got[0].Firing || got[0].FiringSince == nil {
		t.Fatalf("expected firing rule with firing_since, got %+v", got[0])
	}
	found := false
	for _, ev := range d.Audit().Snapshot() {
		if ev.Type == "alert_fired" && ev.AppName == "api" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected alert_fired audit event")
	}

	// More spend while firing — no duplicate alert_fired.
	fired := 0
	for _, ev := range d.Audit().Snapshot() {
		if ev.Type == "alert_fired" {
			fired++
		}
	}
	if _, err := d.RecordSpend("acme", "api", 1.0); err != nil {
		t.Fatalf("record spend: %v", err)
	}
	firedAfter := 0
	for _, ev := range d.Audit().Snapshot() {
		if ev.Type == "alert_fired" {
			firedAfter++
		}
	}
	if firedAfter != fired {
		t.Fatalf("duplicate alert_fired: %d -> %d", fired, firedAfter)
	}

	// Rollover resets spend — rule resolves.
	next := time.Now().UTC().AddDate(0, 1, 0)
	d.RolloverAll(next)
	resolved := false
	for _, ev := range d.Audit().Snapshot() {
		if ev.Type == "alert_resolved" {
			resolved = true
		}
	}
	if !resolved {
		t.Fatal("expected alert_resolved after rollover")
	}
	if got := listAlertRules(t, h, "acme"); got[0].Firing {
		t.Fatal("rule still firing after rollover")
	}

	// Delete.
	delReq := httptest.NewRequest(http.MethodDelete,
		"/v1/alerts?org_id=acme&id="+rule.ID, nil)
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete alert: expected 200, got %d", delRec.Code)
	}
	if got := listAlertRules(t, h, "acme"); len(got) != 0 {
		t.Fatalf("expected no rules after delete, got %+v", got)
	}
}

func TestAlertRuleValidation(t *testing.T) {
	d := newTestServerDaemon(t)
	h := d.HandlerWithAuth("")

	cases := []struct {
		name string
		body string
	}{
		{"missing org", `{"app_name":"api","metric":"budget_spend_usd","op":"gte","threshold":1}`},
		{"bad metric", `{"org_id":"acme","metric":"cpu","op":"gte","threshold":1}`},
		{"bad op", `{"org_id":"acme","metric":"budget_spend_usd","op":"~~","threshold":1}`},
		{"bad severity", `{"org_id":"acme","metric":"budget_spend_usd","op":"gte","threshold":1,"severity":"page"}`},
	}
	for _, tc := range cases {
		rec := putAlertRule(t, h, tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}
}

func TestAlertRuleOrgWideAndDisabled(t *testing.T) {
	d := newTestServerDaemon(t)
	h := d.HandlerWithAuth("")

	for _, app := range []string{"api", "web"} {
		if err := d.Budget().RegisterApp("acme", app, 100.0, 80.0); err != nil {
			t.Fatalf("register %s: %v", app, err)
		}
	}
	// Org-wide rule (no app_name): fires when any app breaches.
	rec := putAlertRule(t, h, `{"org_id":"acme","metric":"budget_spend_usd","op":"gte","threshold":10,"severity":"critical","enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put org-wide rule: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := d.RecordSpend("acme", "web", 12.0); err != nil {
		t.Fatalf("record spend: %v", err)
	}
	got := listAlertRules(t, h, "acme")
	if len(got) != 1 || !got[0].Firing {
		t.Fatalf("expected org-wide rule firing, got %+v", got)
	}
	// Disabled rule never fires even over threshold.
	rec = putAlertRule(t, h, `{"org_id":"acme","app_name":"api","metric":"budget_spend_usd","op":"gte","threshold":1,"severity":"info","enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put disabled rule: %d", rec.Code)
	}
	if _, err := d.RecordSpend("acme", "api", 50.0); err != nil {
		t.Fatalf("record spend: %v", err)
	}
	for _, r := range listAlertRules(t, h, "acme") {
		if !r.Enabled && r.Firing {
			t.Fatalf("disabled rule reported firing: %+v", r)
		}
	}
}

func TestAlertRulesPersistAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	d := NewDaemon(filepath.Join(dir, "cgroups"), filepath.Join(dir, "replicas"))
	d.SetStateDir(stateDir, 0)

	if err := d.Budget().RegisterApp("acme", "api", 100.0, 80.0); err != nil {
		t.Fatalf("register: %v", err)
	}
	rec := putAlertRule(t, d.HandlerWithAuth(""), `{"org_id":"acme","app_name":"api","metric":"budget_spend_usd","op":"gte","threshold":50,"severity":"warning","enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("put: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := d.RecordSpend("acme", "api", 60.0); err != nil {
		t.Fatalf("spend: %v", err)
	}
	// Both the rule PUT and RecordSpend persist synchronously.
	statePath := filepath.Join(stateDir, "state.json")
	if err := d.SaveState(statePath); err != nil {
		t.Fatalf("save state: %v", err)
	}

	d2 := NewDaemon(filepath.Join(dir, "cgroups2"), filepath.Join(dir, "replicas2"))
	if err := d2.LoadState(statePath); err != nil {
		t.Fatalf("load state: %v", err)
	}
	h2 := d2.HandlerWithAuth("")
	rules := listAlertRules(t, h2, "acme")
	if len(rules) != 1 {
		t.Fatalf("expected 1 persisted rule, got %+v", rules)
	}
	// Firing state is runtime-only; re-evaluation on read restores it.
	if !rules[0].Firing {
		t.Fatal("expected rule firing after reload (60 >= 50)")
	}
}

func TestValidateAlertRuleOrgSlugAlwaysChecked(t *testing.T) {
	// Org-wide rule (empty AppName) must still reject a non-slug OrgID —
	// it keys the firing dedupe map and audit events.
	r := &AlertRule{OrgID: "Bad Org!", Metric: "budget_spend_pct",
		Op: "gte", Severity: "warning"}
	if err := ValidateAlertRule(r); err == nil {
		t.Fatal("org-wide rule with invalid OrgID accepted")
	}
	r.OrgID = "acme"
	if err := ValidateAlertRule(r); err != nil {
		t.Fatalf("valid org-wide rule rejected: %v", err)
	}
}
