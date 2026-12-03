# ADR-007: No Billing Surface in v1
- **Status:** Accepted
- **Owner:** Justin Mafie

## Context

SmallCloud is self-hosted open source; there is no payment processor, no subscription, and no plan tier in v1. The question was whether any billing or commercial surface should exist in the product.

## Decision

v1 ships **no billing UI, no payment path, no plan tiers**. Spend figures in the console are a *metered estimate* of resource consumption, labeled as such — they are an operational control, not an invoice. Commercial UX work (EXP-B) stays gated until a real monetization decision exists.

## Alternatives Considered

- **Placeholder pricing page / "contact sales"**: would imply a commercial surface that doesn't exist. Rejected.
- **Stripe integration for a hosted tier**: premature; revisit only if a hosted offering is actually decided.

## Consequences & Failure Modes

- Marketing copy must never imply a payment flow; "spend" always means metered runtime cost.
- If a hosted tier is ever added, billing is a new bounded surface — this ADR is superseded, not amended.
