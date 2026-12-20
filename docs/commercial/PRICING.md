# Pricing & the Hard-Cap Guarantee

Status: implemented mechanics, pre-revenue. Stripe is the system of record
for subscription billing; this document describes what is actually built.

## Plan

- **$5/app/month flat** — hosted control plane (`smallcloud-cp`) sells one
  Stripe subscription per org via Checkout (`POST /v1/billing/checkout`,
  `subscription_data.metadata.org_id` carries the tenant). Self-hosted
  edge daemons require no platform account at all.
- Org subscription state (`trialing|active|past_due|unpaid|canceled`)
  gates mutating deploys: `SubscriptionBlocks` returns 402 on deploy and
  other mutations while canceled/unpaid.

## The hard-cap guarantee (the differentiator)

Incumbent usage-based platforms cannot offer a true hard cap without
breaking their overage revenue. smallcloud can, because the edge daemon
owns enforcement locally:

- Every app carries `budget.max_monthly_usd` + `hard_stop` in
  `smallcloud.toml`; orgs can additionally set an aggregate ceiling via
  `smallcloud org-quota <org> <usd>`.
- The daemon meters spend itself (`daemon/metering.go`) and the budget
  tracker (`daemon/budget.go`) trips mechanically at the cap:
  `ErrBudgetExceeded` / `ErrOrgQuotaExceeded`, the route is marked
  `halted` (traffic stops — this is a circuit breaker, not an alert),
  an audit event (`budget_halted` / `preview_cap_halt`) is recorded, and
  state survives restart via `state.json` + boot reconcile.
- Caps reset on monthly rollover (`BudgetTracker.rollover`), which also
  unhalts apps whose new-month spend is under the cap.
- Metered spend is reported to the CP ledger (`/v1/tunnel/events`,
  kind=metering); cumulative `total_usd` reports upsert so missed ticks
  self-heal.

**Honest caveats:** metered amounts are daemon-side estimates of runtime
accounting — they reconcile with the audit log but are not provider
invoices. The cap bounds *smallcloud-metered* spend; it does not cap
third-party infrastructure the app calls directly.

## Usage statements

`GET /v1/invoice?org_id=<name>&month=YYYY-MM` (account token) returns the
org's usage statement: subscription state, per-app metered line items
(rounded to cents), total, and notes stating amounts are estimates.
Month defaults to the current UTC month; omitted/empty months return an
empty statement rather than erroring.

## Offboarding

`smallcloud export <org_id>` produces the full audit + snapshot + config
bundle in one command (MOAT-SWITCH-03) — customers keep their operational
history regardless of billing relationship.
