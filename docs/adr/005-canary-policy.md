# ADR-005: Canary Release Policy
- **Status:** Accepted
- **Owner:** Justin Mafie

## Context

The release pipeline supports blue-green and canary deploys, but the policy parameters — default traffic split, auto-hold behavior, and promote criteria — were undefined. The designed UI (`11 / Blue-Green & Canary`, `11c`) assumes a slider, a stated auto-hold reason, and a manual promote confirm; this ADR fixes the underlying defaults.

## Decision

- Default canary split: **10%** of traffic to the candidate release on `sc deploy --canary`.
- Auto-hold: when the candidate's error rate exceeds **2× the stable baseline over a 5-minute window**, the canary holds — promote is blocked and the UI displays the reason. Auto-hold clears automatically when the error rate falls back under threshold.
- Promotion is **always manual** (`sc promote` or the console action). The daemon never auto-promotes.
- Holds have **no timeout** — a held canary stays held until a human acts or the error rate clears.

## Alternatives Considered

- **Auto-promote on healthy window**: more moving parts, weaker the product's control story. Rejected.
- **Percentage ramp schedule (10→25→50)**: useful later; adds policy surface for marginal benefit on single-node. Deferred to multi-node era.

## Consequences & Failure Modes

- A noisy-but-harmless error source can wedge a canary indefinitely; operator resolution is `sc promote --force` or `sc rollback`.
- 2× baseline is sensitive at low traffic; the 5-minute window requirement prevents single-request blips from holding.
