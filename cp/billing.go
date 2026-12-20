package cp

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Subscription is the CP-side billing state for an org — populated by
// Stripe webhooks, never written by the daemon.
type Subscription struct {
	OrgID            string `json:"org_id"`
	Status           string `json:"status"` // trialing|active|past_due|unpaid|canceled|incomplete
	Plan             string `json:"plan"`   // "app_monthly" — $5/app/mo flat
	StripeCustomerID string `json:"stripe_customer_id,omitempty"`
	StripeSubID      string `json:"stripe_sub_id,omitempty"`
	UpdatedAt        string `json:"updated_at"`
	// EventCreated is the Stripe event timestamp of the last applied
	// delivery — out-of-order webhook deliveries are dropped, not applied.
	EventCreated int64 `json:"event_created,omitempty"`
}

// MeteredSpend aggregates daemon-reported ledger deltas for the console —
// one direction only: CP never writes the daemon's ledger.
type MeteredSpend struct {
	OrgID    string  `json:"org_id"`
	AppName  string  `json:"app_name"`
	Month    string  `json:"month"`
	DeltaUSD float64 `json:"delta_usd"`
	At       string  `json:"at"`
}

// UpsertSubscription records the Stripe-delivered subscription state.
func (s *Store) UpsertSubscription(orgID string, sub Subscription) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub.OrgID = orgID
	sub.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if s.subs == nil {
		s.subs = make(map[string]Subscription)
	}
	s.subs[orgID] = sub
	s.persistLocked()
}

// SubscriptionFor returns the org's subscription, if any.
func (s *Store) SubscriptionFor(orgID string) *Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subs[orgID]
	if !ok {
		return nil
	}
	out := sub
	return &out
}

// SubscriptionBlocks reports whether billing state blocks deploys. Only
// trialing|active subscriptions allow mutating relays — every other status
// (canceled, unpaid, past_due, incomplete, paused, unknown) fails closed.
// Absent subscription = trial semantics (allowed) — the daemon's own
// spend breaker still applies regardless.
func (s *Store) SubscriptionBlocks(orgID string) bool {
	sub := s.SubscriptionFor(orgID)
	if sub == nil {
		return false
	}
	switch sub.Status {
	case "trialing", "active":
		return false
	}
	return true
}

// OrgIDForName resolves an org name to its ID — only when the name is
// unique across orgs (names are unique per account, not globally).
func (s *Store) OrgIDForName(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	found := ""
	for id, o := range s.Orgs {
		if o.Name == name {
			if found != "" {
				return "" // ambiguous — refuse to guess
			}
			found = id
		}
	}
	return found
}

// OrgForStripeRef resolves the org that owns a Stripe subscription or
// customer id. invoice.payment_failed payloads carry no metadata.org_id —
// the invoice's subscription/customer ids are the only org handle.
func (s *Store) OrgForStripeRef(subID, customerID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if subID != "" {
		for orgID, sub := range s.subs {
			if sub.StripeSubID == subID {
				return orgID
			}
		}
	}
	if customerID != "" {
		for orgID, sub := range s.subs {
			if sub.StripeCustomerID == customerID {
				return orgID
			}
		}
	}
	return ""
}

// maxMeteringRows bounds the in-memory spend ledger — daemon reports
// arrive over the unauthenticated-beyond-secret tunnel and would
// otherwise grow state.json/sqlite without limit.
const maxMeteringRows = 8192

// RecordMetering appends a daemon-reported ledger delta.
func (s *Store) RecordMetering(orgID, appName, month string, deltaUSD float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if month == "" {
		month = time.Now().UTC().Format("2006-01")
	}
	s.metering = append(s.metering, MeteredSpend{
		OrgID: orgID, AppName: appName, Month: month,
		DeltaUSD: deltaUSD, At: time.Now().UTC().Format(time.RFC3339),
	})
	if len(s.metering) > maxMeteringRows {
		s.metering = s.metering[len(s.metering)-maxMeteringRows:]
	}
	s.persistLocked()
}

// SetMeteredTotal upserts a daemon-reported cumulative month total —
// replaces all prior rows for the (org, app, month) key, which supersedes
// any deltas already recorded and self-heals missed reports.
func (s *Store) SetMeteredTotal(orgID, appName, month string, totalUSD float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if month == "" {
		month = time.Now().UTC().Format("2006-01")
	}
	kept := s.metering[:0]
	for _, m := range s.metering {
		if m.OrgID == orgID && m.AppName == appName && m.Month == month {
			continue
		}
		kept = append(kept, m)
	}
	s.metering = append(kept, MeteredSpend{
		OrgID: orgID, AppName: appName, Month: month,
		DeltaUSD: totalUSD, At: time.Now().UTC().Format(time.RFC3339),
	})
	if len(s.metering) > maxMeteringRows {
		s.metering = s.metering[len(s.metering)-maxMeteringRows:]
	}
	s.persistLocked()
}

// MeteringFor returns recorded deltas for an org (console surface).
func (s *Store) MeteringFor(orgID string) []MeteredSpend {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []MeteredSpend
	for _, m := range s.metering {
		if m.OrgID == orgID {
			out = append(out, m)
		}
	}
	return out
}

// InvoiceLineItem is one app's metered spend for the invoice month.
type InvoiceLineItem struct {
	AppName   string  `json:"app_name"`
	AmountUSD float64 `json:"amount_usd"`
}

// OrgInvoice is the account-facing usage statement for one org-month:
// subscription state plus daemon-metered spend aggregated per app.
// Amounts are estimates reported by daemons — Stripe remains the system
// of record for subscription billing; this is the portability/audit
// counterpart (MOAT-COMP-02).
type OrgInvoice struct {
	OrgID        string            `json:"org_id"`
	OrgName      string            `json:"org_name"`
	Month        string            `json:"month"`
	GeneratedAt  string            `json:"generated_at"`
	Currency     string            `json:"currency"`
	Subscription *Subscription     `json:"subscription,omitempty"`
	LineItems    []InvoiceLineItem `json:"line_items"`
	TotalUSD     float64           `json:"total_usd"`
	Notes        []string          `json:"notes"`
}

// validInvoiceMonth accepts only canonical YYYY-MM with month 01–12.
func validInvoiceMonth(month string) bool {
	if len(month) != 7 || month[4] != '-' {
		return false
	}
	for i, c := range month {
		if i == 4 {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	m := int(month[5]-'0')*10 + int(month[6]-'0')
	return m >= 1 && m <= 12
}

// InvoiceFor builds the org's usage statement for month ("" → current
// UTC month). MeteredSpend rows are additive-safe to sum: cumulative
// total reports upsert-replace all prior rows for their key, so each
// surviving row is either a standalone delta or the latest cumulative
// total plus any later deltas.
func (s *Store) InvoiceFor(org *Org, month string) (OrgInvoice, error) {
	if month == "" {
		month = time.Now().UTC().Format("2006-01")
	}
	if !validInvoiceMonth(month) {
		return OrgInvoice{}, fmt.Errorf("month must be YYYY-MM")
	}

	byApp := make(map[string]float64)
	for _, m := range s.MeteringFor(org.ID) {
		if m.Month != month {
			continue
		}
		byApp[m.AppName] += m.DeltaUSD
	}
	apps := make([]string, 0, len(byApp))
	for app := range byApp {
		apps = append(apps, app)
	}
	sort.Strings(apps)

	inv := OrgInvoice{
		OrgID: org.ID, OrgName: org.Name, Month: month,
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Currency:    "USD",
		LineItems:   make([]InvoiceLineItem, 0, len(apps)),
		Notes: []string{
			"Amounts are daemon-metered estimates reconciled against each daemon's audit log; they are not Stripe invoice line items.",
			"Subscription plan billing is handled by Stripe; this statement summarizes metered usage for the period.",
		},
	}
	if sub := s.SubscriptionFor(org.ID); sub != nil {
		inv.Subscription = sub
	}
	for _, app := range apps {
		amount := math.Round(byApp[app]*100) / 100
		inv.LineItems = append(inv.LineItems, InvoiceLineItem{AppName: app, AmountUSD: amount})
		inv.TotalUSD += amount
	}
	inv.TotalUSD = math.Round(inv.TotalUSD*100) / 100
	if len(inv.LineItems) == 0 {
		inv.Notes = append(inv.Notes, "No metered usage reported for this period.")
	}
	return inv, nil
}

// verifyStripeSignature checks Stripe-Signature: t=ts,v1=hmac over
// "ts.body" with the endpoint secret, ±5min tolerance. Same scheme as
// the daemon's GitHub HMAC check — CP is the endpoint owner here.
func verifyStripeSignature(header string, body []byte, secret string, now time.Time) bool {
	if secret == "" {
		return false
	}
	var ts, sig string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			sig = v
		}
	}
	if ts == "" || sig == "" {
		return false
	}
	tsInt, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	if now.Sub(time.Unix(tsInt, 0)) > 5*time.Minute || time.Until(time.Unix(tsInt, 0)) > 5*time.Minute {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(sig), []byte(want)) == 1
}

// handleStripeWebhook receives Stripe deliveries (its own signature
// verify — CP is transport owner here, not a passthrough). Handled
// events map to Subscription state; unknown events 202-ack.
func (s *Server) handleStripeWebhook(w http.ResponseWriter, r *http.Request) {
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	if !verifyStripeSignature(r.Header.Get("Stripe-Signature"), body, s.stripeSecret, time.Now().UTC()) {
		writeErr(w, http.StatusUnauthorized, "bad stripe signature")
		return
	}
	var ev struct {
		Type    string `json:"type"`
		Created int64  `json:"created"`
		Data    struct {
			Object struct {
				ID           string `json:"id"`
				Customer     string `json:"customer"`
				Status       string `json:"status"`
				Subscription string `json:"subscription"`
				Parent       struct {
					SubscriptionDetails struct {
						Subscription string `json:"subscription"`
					} `json:"subscription_details"`
				} `json:"parent"`
				Metadata struct {
					OrgID   string `json:"org_id"`
					OrgName string `json:"org_name"`
				} `json:"metadata"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid stripe payload")
		return
	}
	orgID := ev.Data.Object.Metadata.OrgID
	if orgID == "" && ev.Data.Object.Metadata.OrgName != "" {
		// org_name is a fallback hint, not a key — resolve it to the org
		// ID or the subscription lands under a name key that
		// SubscriptionFor(org.ID) never finds (billing fails open).
		orgID = s.store.OrgIDForName(ev.Data.Object.Metadata.OrgName)
	}
	if orgID == "" && ev.Type == "invoice.payment_failed" {
		// Invoices carry no org metadata — resolve via the subscription
		// (or customer) id recorded when the subscription was upserted.
		subID := ev.Data.Object.Subscription
		if subID == "" {
			subID = ev.Data.Object.Parent.SubscriptionDetails.Subscription
		}
		orgID = s.store.OrgForStripeRef(subID, ev.Data.Object.Customer)
	}
	if orgID == "" {
		switch ev.Type {
		case "invoice.payment_failed",
			"customer.subscription.created",
			"customer.subscription.updated",
			"customer.subscription.deleted":
			// Lifecycle events may arrive before checkout metadata is
			// resolvable — a 2xx would permanently drop them (Stripe
			// does not retry), leaving the org without a subscription
			// record and billing-gating fail-open. 500 retries.
			writeErr(w, http.StatusInternalServerError, "org unresolved")
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"outcome": "no_org"})
		return
	}
	// Stripe retries and out-of-order deliveries must not roll state
	// back — drop events older than the last applied one for this org.
	if ev.Created > 0 {
		if cur := s.store.SubscriptionFor(orgID); cur != nil && cur.EventCreated > ev.Created {
			writeJSON(w, http.StatusAccepted, map[string]string{"outcome": "stale_event"})
			return
		}
	}
	switch ev.Type {
	case "customer.subscription.created", "customer.subscription.updated":
		s.store.UpsertSubscription(orgID, Subscription{
			Status:           ev.Data.Object.Status,
			Plan:             "app_monthly",
			StripeCustomerID: ev.Data.Object.Customer,
			StripeSubID:      ev.Data.Object.ID,
			EventCreated:     ev.Created,
		})
	case "customer.subscription.deleted":
		s.store.UpsertSubscription(orgID, Subscription{
			Status:           "canceled",
			Plan:             "app_monthly",
			StripeCustomerID: ev.Data.Object.Customer,
			StripeSubID:      ev.Data.Object.ID,
			EventCreated:     ev.Created,
		})
	case "invoice.payment_failed":
		sub := s.store.SubscriptionFor(orgID)
		if sub == nil {
			// No recorded subscription yet (payment_failed can beat
			// subscription.created) — still fail closed: an unresolved
			// past_due must block mutating relays, not silently allow.
			sub = &Subscription{OrgID: orgID, Plan: "app_monthly"}
		}
		sub.Status = "past_due"
		sub.EventCreated = ev.Created
		s.store.UpsertSubscription(orgID, *sub)
	}
	writeJSON(w, http.StatusOK, map[string]string{"outcome": "recorded"})
}

// handleGetSubscription is the account-authed console surface.
func (s *Server) handleGetSubscription(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	orgName := r.URL.Query().Get("org_id")
	org := s.store.OrgForAccount(acct.ID, orgName)
	if org == nil {
		writeErr(w, http.StatusForbidden, "org not found for account")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"subscription": s.store.SubscriptionFor(org.ID),
	})
}

// handleMetering is the account-authed metering surface for the console.
func (s *Server) handleMetering(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	orgName := r.URL.Query().Get("org_id")
	org := s.store.OrgForAccount(acct.ID, orgName)
	if org == nil {
		writeErr(w, http.StatusForbidden, "org not found for account")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"metering": s.store.MeteringFor(org.ID),
	})
}

// handleInvoice serves the org's usage statement for a month — the
// billing counterpart of the metering ledger (MOAT-COMP-02). Account-
// authed and org-scoped exactly like /v1/metering.
func (s *Server) handleInvoice(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	orgName := r.URL.Query().Get("org_id")
	org := s.store.OrgForAccount(acct.ID, orgName)
	if org == nil {
		writeErr(w, http.StatusForbidden, "org not found for account")
		return
	}
	inv, err := s.store.InvoiceFor(org, r.URL.Query().Get("month"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, inv)
}
