# SmallCloud — Commercial UX

**Classification:** Concept exploration

## Model truth
SmallCloud is MIT open source, self-hosted. **No billing system exists.** Any hosted/commercial tier is an approved expansion candidate (EXP-B) — designed for, not shipped.

## What this means for design today
- "Pricing" page = licensing honesty: MIT, self-hosted, your infra costs.
- Spend shown in UI = **metered estimate** of infra usage, labeled as such — never framed as an invoice.
- Donation/sponsorship surfaces may exist but never gate features.

## Future hosted tier (EXP-B, approved expansion)
$5/app/mo flat platform subscription; per-org credentials, tenant isolation, Stripe. The budget circuit breaker design already anticipates org-level caps — the same UX serves both worlds.

## Guardrails
Never design paywall dark patterns into the OSS console. Upgrade surfaces, if any, live in settings — never on the deploy path.
