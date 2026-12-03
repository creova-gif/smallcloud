# ADR-008: Single-Node Is v1 Truth
- **Status:** Accepted
- **Owner:** Justin Mafie

## Context

The console has a Nodes surface (`13c`) and `sc node register` exists, but scheduling, rebalancing, and failover across nodes were only concepts. The risk is the UI implying orchestration the daemon doesn't have.

## Decision

v1 is **single-node semantics**: apps run where they're placed, placement is displayed read-only, and there is no scheduler, rebalance, or failover path. `sc node register` registers capacity for future use and shows node health — it does not trigger placement.

When scheduling eventually lands, the contract will be an optional `node` constraint field on the app — not a placement wizard in the console.

## Alternatives Considered

- **Hide node registration in v1**: registering nodes early is harmless and makes the future migration observable. Kept.
- **Best-effort scheduler now**: a bad scheduler is worse than none — silent placement surprises violate the product's honesty contract. Rejected.

## Consequences & Failure Modes

- No HA: a node loss takes its apps down; alerts + restart are the recovery story, documented in `SECURITY_UX` and marketing limits copy.
- Multi-node UI elements that exist (node table, heartbeat, capacity bars) are monitoring, not orchestration.
