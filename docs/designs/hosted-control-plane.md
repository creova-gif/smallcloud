# Hosted Control Plane — smallcloud cloud

Status: draft — architecture phase, precedes all B-hosted implementation
Supersedes: the deferred half of `expb-selfhost-hosted-boundary.md`
User decision (2026-11-29): BOTH modes — relay to user daemons (BYO compute)
AND CP-hosted compute. UI vocabulary: Paper file `01M8HPGJS1WXFXV2BH9X1C4AHA`
(botanical token set: cloud/mist/sage/ink + mint accent; console pages for
Observability, Budget, Deployment, Infrastructure already designed).

## Shape

One new deployable: `smallcloud-cp` (control plane service, its own Go
binary — NOT a mode of the daemon; the daemon must run without CP).

Two compute modes behind ONE app surface:

```
            ┌──────────────────────────────────────────────┐
            │              smallcloud-cp                    │
            │  authn · accounts/orgs · Stripe billing       │
            │  token mint · bucket provisioning · webhooks  │
            │  console (Paper design system)                │
            └───────┬──────────────────────┬────────────────┘
                    │ tunnel (daemon dials │ node pool
                    │ OUT — nothing        │ (WorkerPool
                    │ inbound needed)      │  primitives exist)
            ┌───────▼────────┐      ┌──────▼───────┐
            │ BYO daemon     │      │ CP-managed   │
            │ (user's metal, │      │ daemon fleet │
            │ behind NAT ok) │      │ (per-region) │
            └────────────────┘      └──────────────┘
```

`deploy --cloud` routes by org config: `compute: linked` → tunnel to the
org's BYO daemon; `compute: hosted` → node-pool `SelectNode` → the CP-side
daemon fleet (same daemon binary, CP-launched).

## Components

### 1. Control plane service (`cp/` package)

Entities (SQLite + Litestream — dogfood; Postgres only if scale demands):
`Account`, `Org`, `OrgMember`, `DaemonLink`, `App` (registry mirror),
`Subscription`, `ManagedBucket`, `Delivery` (webhook/tunnel work queue).

API surface (versioned, same `/v1` conventions + typed error codes):
- `POST /v1/accounts`, sessions, org membership — auth for humans.
- `POST /v1/links` → one-time pairing code (10min TTL).
- `POST /v1/daemons/register` — daemon exchanges pairing code for a
  long-lived `sc_cp_*` credential + its `daemon_id`.
- `GET/POST /v1/tunnel` — daemon connects out (see §2).
- `POST /v1/apps/...` — same verbs as daemon `/v1`, routed to compute.
- `GET /v1/console/...` — console data (UI = Paper pages, Phase 4).

### 2. The tunnel (the load-bearing piece)

Daemon dials OUT to CP — works behind NAT/CGNAT, no inbound exposure, no
TLS termination question at the daemon side (tunnel is mTLS'ed or bearer-
authed WebSocket):

- Transport: **long-poll request relay** (decided CP-0 — stdlib-only, no
  WS codec, no new dep): daemon `GET /v1/tunnel/poll` blocks ~25s for a
  task `{id, method, path, headers, body_b64}`, executes it against its
  local `Handler()`, and POSTs `{id, status, headers, body_b64}` to
  `/v1/tunnel/respond`. Streaming bodies buffer (1MiB bound, same as the
  daemon's request cap). Upgrade path to WS if live-tail latency matters.
- Framing: the tunnel multiplexes request/response pairs
  (`{id, method, path, headers, body_stream}`). CP relays its `/v1` calls to
  the linked daemon's `Handler()` — the daemon sees an ordinary local
  request, scoped-token enforced (CP presents the org-scoped token it
  minted — see §3).
- One tunnel per daemon; reconnect with jittered backoff; CP marks the
  link `connected|stale|offline` from heartbeat age (WorkerPool's
  PruneStale pattern, lifted).
- Metering (EXP-G ledger summaries) and replica health travel the same
  tunnel as daemon→CP events, distinct frame kind.

### 3. Identity & scoped auth across the boundary

The org-scoped `TokenRecord` model (EXP-B) is the contract:

- CP mints a `org_scope=<org>` token PER LINKED DAEMON and pushes it over
  the tunnel at link time — daemon stores it like any TokenRecord, so CP
  traffic gets real tenant isolation, not a god-mode side channel.
- Human→CP auth is CP's own session/JWT; human→daemon stays local tokens.
  `deploy --cloud` = CP-authed call into CP's API; the daemon never sees
  the human's CP credential.
- Pairing: `smallcloud cloud link` → user pastes the one-time code →
  daemon POSTs `/v1/daemons/register`, stores `{cp_url, daemon_id,
  sc_cp_* cred}` in DaemonState. `cloud unlink` forgets + revokes.

### 4. Stripe billing (CP-owned)

- Product: `$5/app/mo` flat platform subscription, metered per registered
  app (hosted compute priced separately later).
- CP owns Stripe keys + webhook endpoint (`/webhooks/stripe`, its own
  signature verify). Subscription state → `Subscription{org, app_count,
  status}`; breaker enforcement STAYS on the daemon (`max_monthly_usd`
  covers infra spend; the platform fee is CP's concern, enforced by
  quota checks at deploy time via the CP→daemon org-quota push).
- Metering flows UP: daemon pushes EXP-G ledger deltas over the tunnel →
  CP shows live spend in console + future usage pricing input. One
  direction only — CP never writes the ledger.

### 5. Managed Litestream buckets

- CP provisions per-org S3 prefixes (`s3://sc-managed/<org>/<app>`) with
  scoped IAM creds, delivered over the tunnel at first deploy.
- Daemon writes `replica_url` into `appMeta` — from there the EXP-E
  supervisor + drills work unchanged (litestream config has no lease field — fencing is CP-side per ADR-014). This is why EXP-E
  shipped first.

### 6. Webhook relay

- GitHub delivers to `https://cp.example.com/webhooks/github` (public,
  stable). CP looks up the repo→binding's daemon, enqueues the raw body,
  pushes it down the tunnel to the daemon's `/webhooks/github`.
- End-to-end integrity: CP forwards the raw body + `X-Hub-Signature-256`
  verbatim; the daemon's existing HMAC check verifies against ITS secret —
  CP is transport, not a trust point. Delivery IDs dedupe both sides.

### 7. Hosted compute (mode B)

- CP launches daemon instances on its own hosts (or VMs) — the SAME
  daemon binary, configured `compute: hosted`, auto-registered into a
  CP-side `WorkerPool` (register/heartbeat/select already exist).
- `deploy --cloud` on a hosted org: `SelectNode(region)` → CP calls that
  node's daemon `/v1` over the node network. App placement recorded in
  `App.placement`.
- Multi-tenant isolation for real = the compute-isolation gap
  (THREAT_MODEL §4.2, rootless/Podman or microVM) is a hard prerequisite
  for SELLING hosted compute — BYO relay can ship without it.

### 8. Console

CP serves the console from the Paper design file (botanical tokens:
`--color-cloud #EEF4EA`, ink `#1A2420`, mint `#B7F3AC`/`#3E7C4F`; Space
Grotesk display, Inter UI, JetBrains Mono). Pages already designed map to
CP data: Observability→metering/events, Budget→breakers, Deployment→
releases/previews, Infrastructure→nodes/replicas.

## Phasing (each independently shippable)

| Phase | Ships | Depends on |
|---|---|---|
| CP-0 | cp skeleton, accounts/orgs, link flow, tunnel (WS or h2 — decide at impl) | EXP-B tokens |
| CP-1 | relay: deploy/status/logs over tunnel + webhook relay | CP-0 |
| CP-2 | Stripe subscriptions + metering ingress + managed buckets | CP-1 |
| CP-3 | hosted compute: CP-side node pool, deploy --cloud compute=hosted | CP-1 + compute isolation |
| CP-4 | console UI per Paper file | CP-2 |

## Open decisions for implementation phase

1. ~~Tunnel transport~~ — decided: long-poll relay (stdlib-only).
2. CP datastore: dogfooded SQLite+Litestream (preferred — proves the
   product) vs Postgres if multi-writer needed on day 1.
3. Hosted-compute substrate: bare daemon on VMs vs Podman rootless — gate
   is THREAT_MODEL §4.2 sign-off, not code.

## Non-goals

- Multi-region replication of CP itself, HA — v1 is one CP instance +
  Litestream backup (the RPO story we now sell, eaten).
- Free tier / trials — pricing is flat $5/app/mo, CP-2 decides metering
  edge cases (previews do NOT count as apps — they're capped children).
- Migration path self→hosted for existing apps — v2 (needs backup/restore
  over the tunnel, pieces exist separately).
