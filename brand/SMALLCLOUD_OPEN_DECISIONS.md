# SmallCloud — Open Product Decisions

**Status:** ✅ Accepted 2025-11-28 — promoted to `docs/adr/005`–`009`. This doc retained as the decision rationale record.

## D1 — Canary policy → ADR-005

| Question | Proposed default | Rationale |
|---|---|---|
| Default canary % | 10% | Matches all designed UI copy; safe for single-node |
| Auto-hold threshold | error-rate >2× stable baseline over 5 min | Daemon already computes per-release error rates |
| Promote criteria | manual always; auto-hold clears only, never auto-promotes | The product promise is control, not cleverness |
| Hold timeout | none — holds until human acts or error rate clears | Silence is safer than silent promote |

**UI already assumes:** slider exists, auto-hold states its reason, promote is a confirm. ✅ compatible

## D2 — Metering scope → ADR-006

| Question | Proposed default | Rationale |
|---|---|---|
| What counts toward cap | container CPU-seconds + memory-seconds + bytes served by Caddy | All three are measurable by the daemon with zero third-party trust |
| What does NOT count | provider VM cost, egress beyond Caddy, storage at rest | Can't see provider invoice; storage is quota-bounded anyway |
| Metering granularity | per-second, persisted to SQLite every 30s | Single-writer-safe; restart loses ≤30s of meter — acceptable + disclosed |

**UI already assumes:** "metered SmallCloud runtime only" disclaimer on every spend surface. ✅ compatible

## D3 — Billing / commercial surface → ADR-007

**Proposed: do not build billing in v1.** Spend display is a *metered estimate*, labeled as such; there is no payment path in the product. EXP-B (commercial UX) stays gated until pricing is a real decision.

**UI already assumes:** no billing nav item exists anywhere. ✅ compatible

## D4 — Multi-node scheduling → ADR-008

**Proposed: single-node is v1 truth.** Nodes board (`13c`) is read-only placement display; `sc node register` adds capacity for future scheduling but v1 does not rebalance or failover. When scheduling lands: apps get a `node` constraint field, not a scheduler wizard.

**UI already assumes:** node detail shows placed workloads read-only; no "move app" control exists. ✅ compatible

## D5 — Smaller open questions (from handoff) → ADR-009

| Question | Proposed | Rationale |
|---|---|---|
| Halt: reject at Caddy or drain first? | Reject at Caddy instantly (503 + halt page) | Drain implies grace spend — cap is a hard promise |
| Team roles beyond owner/member? | Defer — owner/member is enough for v1 | RBAC design exists in `SECURITY_UX` scopes vocabulary |
| Preview apps share parent cap? | Yes — previews meter into parent cap | One number per app; simplest honest model |
| Log retention default? | 30d for app logs, 90d for audit log | Audit outlives app logs — compliance habit |

## Sign-off

✅ All rows approved 2025-11-28. ADRs: `005-canary-policy`, `006-metering-scope`, `007-no-billing-in-v1`, `008-single-node-truth`, `009-operational-defaults`. UI copy locked as designed — no artboard revisions needed.
