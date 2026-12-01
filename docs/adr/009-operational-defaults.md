# ADR-009: Operational Defaults — Halt, Roles, Previews, Retention
- **Status:** Accepted
- **Owner:** Justin Mafie

## Context

Four small open questions remained in the engineering handoff: halt mechanics, team roles, preview-app caps, and log retention.

## Decision

- **Halt behavior:** at cap, Caddy removes the route instantly and serves the halt page (503 class). No drain grace — draining implies continued spend, which contradicts a hard cap.
- **Team roles:** owner + member only in v1. The scope vocabulary (`org`, `app`, `read-only`) in `SECURITY_UX` stays for tokens, but human RBAC is deferred.
- **Preview apps:** meter into the **parent app's cap** — one number per app, no separate preview budgets.
- **Log retention:** app logs **30 days**, audit log **90 days** — audit outlives app logs.

## Alternatives Considered

- **Drain-before-halt**: violates the hard-cap promise; a cap that lets you finish in-flight work can spend past itself. Rejected.
- **90d app logs**: storage cost on small nodes; 30d covers incident forensics for the target user. Rejected.
- **Separate preview caps**: two meters per app is more confusing than protective. Rejected.

## Consequences & Failure Modes

- In-flight requests at halt are rejected — accepted as the price of a hard guarantee.
- Long-running investigations needing >30d of app logs must export or aggregate externally.
