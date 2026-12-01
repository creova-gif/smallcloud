# ADR-006: Spend Metering Scope
- **Status:** Accepted
- **Owner:** Justin Mafie

## Context

The budget circuit breaker needs a defined meter. Every spend surface in the product carries the disclaimer "metered SmallCloud runtime spend — third-party provider invoices are not included"; this ADR defines what the meter actually counts.

## Decision

Metered spend per app counts:

- **Container CPU-seconds** at the configured per-second rate for the app's tier.
- **Memory-seconds** (allocated, not resident).
- **Bytes served by Caddy** for the app's routes.

Explicitly **not counted**: provider VM cost, egress beyond what Caddy serves, storage at rest (quota-bounded separately), and the daemon's own overhead.

Granularity: per-second accrual, persisted to the SQLite store every **30 seconds**. A daemon restart can lose up to 30s of accrued meter — under-metering, disclosed, never over.

## Alternatives Considered

- **Metering provider invoices**: impossible — the daemon cannot see the provider's billing. Rejected by physics.
- **Per-request metering**: requires request-level accounting in Caddy; byte volume is a good proxy and much cheaper. Rejected.

## Consequences & Failure Modes

- The meter can under-report by ≤30s after a crash — the cap may halt slightly late, never early. Documented in `BUDGET_UX`.
- Adding a new metered dimension later changes observed spend; version the metering model and note changes in the changelog.
