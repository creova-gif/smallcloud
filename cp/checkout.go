package cp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// StripeCheckout configures the subscription-creation half of billing
// (CP-2 delivered webhook consumption; this completes the loop). The
// API call is a plain form POST — no stripe-go dependency, matching the
// codebase's stdlib-only discipline.
type StripeCheckout struct {
	SecretKey  string // sk_live_/sk_test_ — server-side only
	PriceID    string // price_... for the $5/app/mo plan
	PublicURL  string // CP's public base URL for success/cancel redirects
	APIBase    string // test seam; default https://api.stripe.com
	HTTPClient *http.Client
}

// SetStripeCheckout enables POST /v1/billing/checkout.
func (s *Server) SetStripeCheckout(cfg StripeCheckout) {
	if cfg.APIBase == "" {
		cfg.APIBase = "https://api.stripe.com"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}
	s.stripeCheckout = &cfg
}

// handleBillingCheckout creates a Stripe Checkout Session for the org's
// $5/app/mo subscription. subscription_data.metadata.org_id carries the
// internal org ID — the webhook resolves Subscription state by it.
func (s *Server) handleBillingCheckout(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	if s.stripeCheckout == nil || s.stripeCheckout.SecretKey == "" || s.stripeCheckout.PriceID == "" {
		writeErr(w, http.StatusNotImplemented, "stripe checkout not configured (STRIPE_SECRET_KEY/STRIPE_PRICE_ID)")
		return
	}
	var req struct {
		OrgID string `json:"org_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxTaskBody)).Decode(&req); err != nil || req.OrgID == "" {
		writeErr(w, http.StatusBadRequest, "org_id required")
		return
	}
	org := s.store.OrgForAccount(acct.ID, req.OrgID)
	if org == nil {
		writeErr(w, http.StatusForbidden, "org not found for account")
		return
	}
	// One subscription per org — the Idempotency-Key only dedupes client
	// retries; a fresh key would mint a second Stripe subscription.
	if sub := s.store.SubscriptionFor(org.ID); sub != nil && sub.Status != "canceled" {
		writeErr(w, http.StatusConflict, "org already has a subscription ("+sub.Status+")")
		return
	}
	checkoutURL, err := s.createCheckoutSession(r.Context(), acct, org, r.Header.Get("Idempotency-Key"))
	if err != nil {
		writeErr(w, http.StatusBadGateway, "stripe checkout: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"checkout_url": checkoutURL})
}

func (s *Server) createCheckoutSession(ctx context.Context, acct *Account, org *Org, idemKey string) (string, error) {
	cfg := s.stripeCheckout
	pub := strings.TrimSuffix(cfg.PublicURL, "/")
	form := url.Values{
		"mode":                                  {"subscription"},
		"line_items[0][price]":                  {cfg.PriceID},
		"line_items[0][quantity]":               {"1"},
		"subscription_data[metadata][org_id]":   {org.ID},
		"subscription_data[metadata][org_name]": {org.Name},
		"success_url":                           {pub + "/console?billing=success"},
		"cancel_url":                            {pub + "/console?billing=cancel"},
	}
	if acct.Email != "" {
		form.Set("customer_email", acct.Email)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		cfg.APIBase+"/v1/checkout/sessions", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.SecretKey)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Idempotency on checkout creation — a client retry carrying the same
	// Idempotency-Key must not mint a second session. Stripe expires keys
	// after 24h, so keying on org.ID alone would replay a stale session
	// forever; each distinct purchase intent gets a fresh key instead.
	if len(idemKey) > 255 {
		idemKey = idemKey[:255]
	}
	if idemKey == "" {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		idemKey = "checkout-" + org.ID + "-" + hex.EncodeToString(b[:])
	} else {
		idemKey = "checkout-" + org.ID + "-" + idemKey
	}
	req.Header.Set("Idempotency-Key", idemKey)
	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("stripe returned %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.URL == "" {
		return "", fmt.Errorf("stripe response missing checkout url")
	}
	return out.URL, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
