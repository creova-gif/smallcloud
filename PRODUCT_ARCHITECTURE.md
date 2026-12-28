# PRODUCT_ARCHITECTURE — smallcloud

Reference architecture distilled from the code (2026-12-28). ADRs in
`docs/adr/` are authoritative for rationale; this file is the map.

## Topology

```
 user/agent ──► CLI / MCP / console ──► CP (cp/, single Go binary)
                     │                     │  accounts, orgs, billing,
                     │                     │  daemon registry, site+console
                     │                     ▼
                     │              tunnel (long-poll)  ◄── daemon polls out
                     │                     │
                     ▼                     ▼
              git push ──► GitHub ──► daemon webhook ──► build/deploy
                                              │
                                    Docker/cgroups v2 + Caddy
                                    Litestream → S3/GCS
                                    budget circuit breaker
```

Two binaries: `smallcloud` (CLI) + `smallcloud-daemon`; optionally
`smallcloud-cp` for the hosted control plane. Daemons reach the CP over an
outbound long-poll tunnel (`/v1/tunnel/poll|respond`) — no inbound ports on
worker nodes. CP→daemon calls ride `/v1/relay/{daemonID}/…` over that tunnel.

## Domain boundaries

- **Daemon** (`daemon/`): owns runtime truth — containers, Caddy routes,
  budgets, metering ledger, audit log, Litestream, edge replicas, drills.
  Single-node truth is ADR-008; org scoping enforced on every store read.
- **CP** (`cp/`): owns tenancy + commerce — accounts→orgs→members, Stripe
  subscription state (fail-closed 402 gate), daemon registry, export merge,
  marketing site, console. Read-replica mode refuses mutations (503
  `CP_READ_ONLY`).
- **CLI** (`cli/`): thin client; local mode talks to a daemon directly,
  `--cloud` mode to the CP.
- **Agent** (`agent/`): MCP tools that re-present scoped tokens per call.

## Data & state

- Daemon state: `state.json` (sealed at rest via `SMALLCLOUD_STATE_KEY`,
  AES-256-GCM `enc:v1:`), per-app SQLite + Litestream WAL replication to
  managed buckets, content-addressed source artifact store.
- CP state: `Store` abstraction — SQLite default, Postgres adapter exists
  (`store_postgres_test.go`), versioned-backend read replicas for HA
  (`docs/designs/cp-read-replicas.md`).
- Audit: append-only ring buffers on both sides; export bundles merge
  multi-daemon audit streams sorted by timestamp (SWITCH-03, PR #68).

## API contracts

- Daemon `/v1/*` and CP `/v1/*` are versioned; `docs/openapi.yaml` is
  drift-locked by test (all mux routes must appear in spec).
- AuthN/Z: account tokens (`sc_acct_*`) for humans, org-scoped relay tokens
  for daemons, scoped API tokens for automation, `sc_share_*` for private-app
  share links, HMAC for GitHub/Stripe webhooks. ADR-004 auth-gates everything
  except healthz/readyz/HMAC-verified webhooks.

## Failure & recovery posture

- Budget circuit breaker halts spend deterministically; metering ledger
  flush-on-shutdown (≤$0.01/app worst case, documented).
- Litestream replicas + `/v1/drill` produce timestamped RPO receipts
  (TRUST-04 evidence accumulating on staging).
- Edge read replicas serve GET/HEAD when lag ≤ threshold; failover promotion
  and traffic steering per ADR-014/016/017.
- Export produces honest partials (`partial:true`, `unreachable_daemons`)
  rather than silent gaps — data portability is a moat, not an afterthought.

## What is deliberately NOT here

No Kubernetes, no message queues, no microservices. The architecture bet
(ADR-001) is single-binary simplicity for 1–100k req/day workloads. Scale
items (CP→Postgres, GCS CAS leases, multi-region) are documented backlog,
not aspirational claims.
