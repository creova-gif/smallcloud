package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/creova-gif/smallcloud/pkg/config"
)

// AlertRule is a persisted, org-scoped threshold rule evaluated against
// live budget state. Firing transitions are audited (alert_fired /
// alert_resolved) so they surface in the events feed and console alerts
// panel — Paper 14b's RULE/CONDITION/STATE columns.
type AlertRule struct {
	ID        string  `json:"id"`
	OrgID     string  `json:"org_id"`
	AppName   string  `json:"app_name,omitempty"` // empty = every app in the org
	Metric    string  `json:"metric"`             // budget_spend_pct | budget_spend_usd | app_halted
	Op        string  `json:"op"`                 // gte | gt | lte | lt | eq | neq
	Threshold float64 `json:"threshold"`
	Severity  string  `json:"severity"` // info | warning | critical
	Enabled   bool    `json:"enabled"`
	CreatedAt string  `json:"created_at"`
}

// AlertStatus is a rule joined with its live evaluation for API reads.
type AlertStatus struct {
	AlertRule
	Firing      bool    `json:"firing"`
	Value       float64 `json:"value"`
	FiringSince *string `json:"firing_since,omitempty"`
}

var alertMetrics = map[string]bool{
	"budget_spend_pct": true,
	"budget_spend_usd": true,
	"app_halted":       true,
}

var alertOps = map[string]bool{
	"gte": true, "gt": true, "lte": true, "lt": true, "eq": true, "neq": true,
}

var alertSeverities = map[string]bool{
	"info": true, "warning": true, "critical": true,
}

// ValidateAlertRule checks a rule payload before persistence.
func ValidateAlertRule(r *AlertRule) error {
	if r.OrgID == "" {
		return fmt.Errorf("org_id required")
	}
	// OrgID must be slug-valid even for org-wide rules (empty AppName) —
	// it keys the firing dedupe map and audit events.
	if !config.IsValidSlug(r.OrgID) {
		return fmt.Errorf("org_id must be a valid lowercase alphanumeric slug")
	}
	if r.AppName != "" {
		if err := validateTenantSlugs(r.OrgID, r.AppName); err != nil {
			return err
		}
	}
	if !alertMetrics[r.Metric] {
		return fmt.Errorf("metric must be one of budget_spend_pct|budget_spend_usd|app_halted")
	}
	if !alertOps[r.Op] {
		return fmt.Errorf("op must be one of gte|gt|lte|lt|eq|neq")
	}
	if !alertSeverities[r.Severity] {
		return fmt.Errorf("severity must be one of info|warning|critical")
	}
	return nil
}

// AlertEngine evaluates rules against AppBudgetState snapshots. Firing
// state is in-memory, keyed ruleID|appName so org-wide rules track each
// app independently: a daemon restart re-evaluates from scratch and may
// re-fire an already-firing rule once — acceptable for audit-signal
// alerting (rules are cheap, transitions are what matter).
type AlertEngine struct {
	mu     sync.Mutex
	rules  map[string]*AlertRule // tenantKey(orgID, appName) — appName may be ""
	firing map[string]time.Time  // ruleID|appName → when it started firing
	// onTransition fires after the engine lock is released for each
	// fire/resolve edge — the daemon wires webhook notification here.
	onTransition func(rule AlertRule, appName string, value float64, resolved bool)
}

func NewAlertEngine() *AlertEngine {
	return &AlertEngine{
		rules:  make(map[string]*AlertRule),
		firing: make(map[string]time.Time),
	}
}

// alertRuleKey scopes rules per org+app+metric: one rule per metric per
// app, so adding an app_halted rule no longer silently replaces the
// app's spend-threshold rule. Rules of different metrics coexist.
func alertRuleKey(orgID, appName, metric string) string {
	return tenantKey(orgID, appName) + "|" + metric
}

// canonicalRuleKey re-keys a persisted rule to the current scheme —
// pre-metric keys (org|app) are migrated on Restore.
func canonicalRuleKey(r *AlertRule) string {
	return alertRuleKey(r.OrgID, r.AppName, r.Metric)
}

// fireKey scopes firing state per org+rule+app — callers may choose
// rule IDs, so two orgs can share an ID; without orgID their transitions
// would suppress or resolve each other's alerts.
func fireKey(orgID, ruleID, appName string) string {
	return orgID + "|" + ruleID + "|" + appName
}

func mintAlertID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "alrt_" + hex.EncodeToString(b)
}

// Restore loads persisted rules (boot path).
func (e *AlertEngine) Restore(rules map[string]*AlertRule) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rules = make(map[string]*AlertRule, len(rules))
	for _, r := range rules {
		if r != nil {
			cp := *r
			e.rules[canonicalRuleKey(&cp)] = &cp
		}
	}
}

// Snapshot returns a copy of all rules keyed for persistence.
func (e *AlertEngine) Snapshot() map[string]*AlertRule {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]*AlertRule, len(e.rules))
	for k, r := range e.rules {
		cp := *r
		out[k] = &cp
	}
	return out
}

// Put creates or replaces a rule (ID empty → mint).
func (e *AlertEngine) Put(r *AlertRule) *AlertRule {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r.ID == "" {
		r.ID = mintAlertID()
	}
	if r.CreatedAt == "" {
		r.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	cp := *r
	e.rules[canonicalRuleKey(&cp)] = &cp
	return &cp
}

// RuleByID returns the org's rule with the given ID, or nil — used by
// handlers that must check the resolved rule's scope before mutating.
func (e *AlertEngine) RuleByID(orgID, id string) *AlertRule {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.rules {
		if r != nil && r.ID == id && r.OrgID == orgID {
			cp := *r
			return &cp
		}
	}
	return nil
}

// Delete removes a rule by ID within an org; reports whether it existed.
func (e *AlertEngine) Delete(orgID, id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for k, r := range e.rules {
		if r.ID == id && r.OrgID == orgID {
			delete(e.rules, k)
			prefix := orgID + "|" + id + "|"
			for fk := range e.firing {
				if len(fk) > len(prefix) && fk[:len(prefix)] == prefix {
					delete(e.firing, fk)
				}
			}
			return true
		}
	}
	return false
}

// List returns rules for an org (appName "" → all), with live state
// evaluated against the supplied budget snapshot provider.
func (e *AlertEngine) List(orgID string, stateFor func(appName string) (AppBudgetState, bool)) []AlertStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]AlertStatus, 0, len(e.rules))
	for _, r := range e.rules {
		if r.OrgID != orgID {
			continue
		}
		st := AlertStatus{AlertRule: *r}
		if !r.Enabled {
			out = append(out, st)
			continue
		}
		if r.AppName == "" {
			// Org-wide rule: firing if any app in the org is firing.
			prefix := r.OrgID + "|" + r.ID + "|"
			for fk, since := range e.firing {
				if len(fk) > len(prefix) && fk[:len(prefix)] == prefix {
					st.Firing = true
					s := since.UTC().Format(time.RFC3339)
					st.FiringSince = &s
					break
				}
			}
		} else if budget, ok := stateFor(r.AppName); ok {
			st.Value = alertValue(r.Metric, budget)
			st.Firing = compareAlert(r.Op, st.Value, r.Threshold)
			if since, ok := e.firing[fireKey(r.OrgID, r.ID, r.AppName)]; ok && st.Firing {
				s := since.UTC().Format(time.RFC3339)
				st.FiringSince = &s
			}
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func alertValue(metric string, st AppBudgetState) float64 {
	switch metric {
	case "budget_spend_usd":
		return st.CurrentUSD
	case "app_halted":
		if st.Halted {
			return 1
		}
		return 0
	default: // budget_spend_pct
		if st.MaxMonthlyUSD <= 0 {
			return 0
		}
		return st.CurrentUSD / st.MaxMonthlyUSD * 100
	}
}

func compareAlert(op string, value, threshold float64) bool {
	switch op {
	case "gte":
		return value >= threshold
	case "gt":
		return value > threshold
	case "lte":
		return value <= threshold
	case "lt":
		return value < threshold
	case "eq":
		return value == threshold
	default: // neq
		return value != threshold
	}
}

// ruleMatches reports whether a rule applies to an app's budget state.
func ruleMatches(r *AlertRule, orgID, appName string) bool {
	return r.OrgID == orgID && r.Enabled && (r.AppName == "" || r.AppName == appName)
}

// Evaluate checks every rule against one app's fresh budget state and
// returns audit events for firing transitions. Called after each budget
// recompute (post-unlock) and on alert-list reads.
// SetTransitionCallback registers the fire/resolve notifier. Called
// outside the engine lock; must not block on engine state.
func (e *AlertEngine) SetTransitionCallback(fn func(rule AlertRule, appName string, value float64, resolved bool)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.onTransition = fn
}

func (e *AlertEngine) Evaluate(orgID, appName string, st AppBudgetState) []AuditEvent {
	e.mu.Lock()
	type transition struct {
		rule     AlertRule
		appName  string
		value    float64
		resolved bool
	}
	var events []AuditEvent
	var fired []transition
	for _, r := range e.rules {
		if !ruleMatches(r, orgID, appName) {
			continue
		}
		val := alertValue(r.Metric, st)
		firing := compareAlert(r.Op, val, r.Threshold)
		fk := fireKey(orgID, r.ID, appName)
		_, wasFiring := e.firing[fk]
		switch {
		case firing && !wasFiring:
			e.firing[fk] = time.Now()
			rc := *r
			fired = append(fired, transition{rule: rc, appName: appName, value: val})
			events = append(events, AuditEvent{
				Type: "alert_fired", OrgID: orgID, AppName: appName,
				Detail: fmt.Sprintf("rule=%s metric=%s value=%.2f threshold=%.2f severity=%s",
					r.ID, r.Metric, val, r.Threshold, r.Severity),
			})
		case !firing && wasFiring:
			delete(e.firing, fk)
			rc := *r
			fired = append(fired, transition{rule: rc, appName: appName, resolved: true})
			events = append(events, AuditEvent{
				Type: "alert_resolved", OrgID: orgID, AppName: appName,
				Detail: fmt.Sprintf("rule=%s metric=%s severity=%s",
					r.ID, r.Metric, r.Severity),
			})
		}
	}
	onTransition := e.onTransition
	e.mu.Unlock()
	if onTransition != nil {
		for _, tr := range fired {
			onTransition(tr.rule, tr.appName, tr.value, tr.resolved)
		}
	}
	return events
}
