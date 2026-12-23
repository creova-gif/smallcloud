# Edge read replicas — serving app reads off Litestream replicas

Status: P1 + P2 + P3a + P3b + P3c implemented — manual fenced failover
promotion, primary demotion, proxy-handoff traffic steering, and
failback all shipped (ADR-016, ADR-017); the full
fence→promote→demote→steer→receipt cycle is drill-verified on the
staging two-daemon stack in both directions — failover receipt
`fence_7b3797e1e91a4398` (steered domain served 200s and accepted
writes throughout) and failback receipt `fence_a60bb7a735dd132d`.
A LAN-scope drill (`fence_1439a8a5b3b23202`) then exercised the real
`SMALLCLOUD_PUBLIC_HOST=https://<lan-ip>:<port>` steer path: the
replica ran on a privileged DinD "node-2" with its own network
namespace (`deploy/prod/docker-compose.lan-node.yml`), the demoted
primary's Caddy proxied the domain across a genuine network hop, and
the cycle completed with `split_brain_window_ms=3000`. That drill
surfaced a real bug — Caddy rewrites `Host` (and defaults SNI) to the
HTTPS upstream authority, so IP-based steer addresses produced
empty-200 responses; the steered render now pins
`header_up Host {http.request.host}` and `tls_server_name <domain>`.
A LAN-scope failback (`fence_5c264afb09288847`,
`split_brain_window_ms=2000`) then promoted the Mac-local node back to
writer and re-placed roles; it exposed a ~40s 503 window while the
demoted DinD node's loopback steer fallback (`http://127.0.0.1:<port>`)
couldn't reach the new writer across the namespace boundary — a
test-harness limitation, not a code defect: production steer addresses
are real hostnames reachable from every node. automatic (unattended)
failover and WAN production measurement outstanding
Gate: this doc precedes implementation (per-phase design-doc gate)
Plan ref: next-wave EXP-E "edge reads" (deferred from EXP-E lifecycle
scope to EXP-B, now unblocked — hosted CP + managed buckets shipped);
roadmap item "Edge read replicas". Companion to
`docs/designs/cp-read-replicas.md` (CP-side read replicas, shipped).

## Problem

Litestream already replicates every configured app's SQLite to
`replica_url` (EXP-E supervisor, RPO drills). But the
replica only serves *disaster recovery* — `litestream restore` runs
inside `Drill`. Reads still hit the single primary container on the
primary daemon. For read-heavy apps the platform can do better: keep a
restored copy on an edge node and route safe reads to it.

The hard constraint, stated up front: **apps are arbitrary containers
that own their read path.** The platform cannot intercept an app's SQL.
What it *can* do is run a second instance of the same image against a
restored replica database and steer traffic to it — which only works
for apps that tolerate a read-only, slightly-stale database. That
constraint shapes the whole design: edge reads are opt-in per app,
lag-bounded, and degrade to the primary rather than serve wrong data.

## Mechanism

```
primary daemon                          edge daemon (worker node)
┌──────────────────────┐                ┌────────────────────────────┐
│ app container        │  litestream    │ replica-sync loop          │
│ SQLite /data/app.db  │ ─────────────► │   litestream restore -o …  │
│ (reads+writes)       │   replica_url  │   (every sync_ms*10,       │
│                      │                │    bounded backoff)        │
│ Caddy :443           │                │ app container (same image) │
│  GET/HEAD ──┬──► edge│◄── upstream ───│   DB = restored replica,   │
│  other  ────┴──► primary             │   mounted read-only,       │
└──────────────────────┘                │   SC_READ_REPLICA=1        │
                                        └────────────────────────────┘
```

1. **Replica sync (edge).** A `ReplicaSyncLoop` per assigned app runs
   `litestream restore -config <yml> -o <dir>` on an interval derived
   from `sync_ms` (default 10× sync interval, floor 5s, cap 60s) with
   the same bounded-backoff discipline as the replicate supervisor.
   Restore is atomic (litestream writes to temp + rename); the app
   container is (re)started only when the restored generation's
   timestamp advances — no restart churn on identical replicas.
   Credentials come from the same managed-bucket path the primary
   uses (`managedCredsFor`), scoped per org/app.
2. **Read-only instance.** The edge runs the app's *current release
   image* with: replica DB bind-mounted read-only at the app's
   `sqlite_path`, `SC_READ_REPLICA=1` env (templates learn to open the
   DB `?mode=ro` / `PRAGMA query_only`), no litestream child, no
   budget metering (reads don't accrue app spend — metering stays on
   the primary), and a name suffix `-ro` so it can never collide with
   a real app.
3. **Traffic split (phase 2).** Caddy already renders
   `weighted_round_robin` for canary. For read-split apps the route
   gains a matcher: `method GET HEAD` → edge upstream, everything
   else → primary. Lag guard: the edge publishes
   `smallcloud_replica_lag_seconds` (now − replica generation
   timestamp); Caddy can't read metrics, so the *daemon* decides —
   when lag > `read_replica_max_lag_s` (default 30s) or the replica is
   unhealthy, it removes the edge upstream from the rendered config
   and traffic falls back to primary automatically.
4. **Placement.** `WorkerPool`/`SelectNode` already register and pick
   nodes; CP `Placement` gains `read_replicas: [{daemon_id, lag}]`.
   v1 keeps it daemon-local: `SMALLCLOUD_EDGE_READS=1` on a daemon
   makes it eligible to host replicas for apps whose config sets
   `read_replicas = true`. Cross-node restore is the same litestream
   path — the edge needs only the replica_url + creds, not the primary
   DB.

## Phasing

- **Phase 1 (this design's first implementation):** replica-sync loop
  + read-only instance lifecycle + status/metrics surface
  (`ReplicaStatus`-style declared states: `syncing|serving|stale|
  missing_binary|no_replica`). Traffic is *not* split yet — operators
  reach the replica at its own hostname for validation. Ships the
  risky moving part (continuous restore correctness) behind a flag.
- **Phase 2:** `read_replicas = true` config + Caddy GET/HEAD split +
  lag-guard fallback + console surface.
- **Phase 3:** CP-driven multi-edge placement, per-region replicas,
  replica-aware failover (edge promotes to primary on primary loss —
  pairs with the existing Drill machinery). Detail below.

## Phase 3 detail — multi-edge placement + failover

P3 splits into two independently shippable milestones; P3a is
self-contained, P3b is the dangerous half and gets its own gate.

### P3a — placement

**Capability advertisement.** `LinkedDaemon` gains
`capabilities: ["edge_reads"]`, reported at register time and
refreshed on heartbeat (`SMALLCLOUD_EDGE_READS=1` daemons only).
CP learns eligibility without probing.

**Assignments.** `cp_state` gains `replica_assignments`:
`{org, app, primary_daemon, replica_daemon, state, lag_seconds,
last_seen}`. Two creation paths, both explicit:

- Operator/console: "place read replica on node X" per app.
- Auto: when an app deploys with `read_replicas = true` and the org
  has ≥2 `edge_reads` daemons, CP assigns the least-loaded eligible
  daemon *other than* the primary's (same-node replicas already
  exist via the local path).

**Spec delivery.** The edge daemon pulls its assignments via a new
daemon-authed `GET /v1/daemons/replica-assignments`, same pattern as
`/v1/daemons/github-token`. The assignment carries the replica spec
**only for managed-bucket apps in v1**: CP already holds managed
replica creds (the `/v1/daemons/bucket` vending path), so it can hand
the edge `{replica_url, bucket creds}` without ever seeing sealed app
env. BYO `replica_url` apps stay single-node until a sealed-spec
push exists (documented non-goal for P3a).

**Execution.** The edge daemon feeds each assignment into the
existing `EdgeReplicaSupervisor` — same restore loop, same RO
container, same declared states. The daemon reports lag back through
the assignment heartbeat; CP placement + console show per-region
replica health. Caddy split on the edge is unchanged: the replica is
just another eligible upstream on that node.

### P3b — failover promotion (implemented, ADR-016)

Promotion is the split-brain surface; it shipped only after the P3a
staging soak produced real replica evidence. The shipped mechanism
implements every constraint below:

- **CP is the arbiter.** `POST /v1/apps/{org}/{app}/promote`
  (account-authed, optional `{"drill":true}`) mints a `fence_<rand>`
  token on the assignment row — granted only when the primary
  daemon's heartbeat is stale (>90s) unless drilling. No
  daemon-to-daemon authority. `GET .../failover` serves persisted
  `FailoverReceipt`s.
- **Primary demotion is mandatory, not optional.** CP delivers
  `demotions:[{org,app,fence_token}]` on every daemon's assignments
  poll (all linked daemons poll, not just `edge_reads` ones) plus a
  best-effort tunnel fast-path `POST /v1/internal/demote`. The
  demoted daemon stops route+containers+litestream, best-effort
  restores its DB copy, sets sticky `meta.Demoted`, and acks via the
  wants channel's `demoted` list. The fence row closes — receipt
  written (`split_brain_window_ms = demoted_at − fenced_at`),
  assignment deleted — when the *second* of {edge promotion confirm,
  demotion ack} lands; an early ack never deletes the fence the edge
  still needs to see.
- **Promotion = config flip, not new machinery.** The edge daemon
  halts the RO replica (keeping the restored DB), starts the same
  build RW on the same port, points `litestream replicate` at the
  same replica_url, takes the route when a domain exists, flips meta
  (`Promoted`, `PromoteFence`, `PromotedDBPath`), and echoes the
  fence token on its next want — CP confirms `fenced→promoted` only
  on a matching want from the assigned daemon.
- **Drill-first.** `{"drill":true}` bypasses the heartbeat gate so the
  full fence→promote→demote→receipt sequence runs against a live
  primary; receipts are the measured `split_brain_window_ms`
  evidence. Manual promote only — no automatic path exists.

### P3c — traffic steering (implemented, ADR-017)

The P3b drill proved the data-plane flip but exposed the traffic-plane
gap: the app's public domain lived on the *previous* primary's Caddy,
which deletes the route on demotion — post-failover the domain is dark
while the promoted node serves on its own edge. P3c implements
**proxy-handoff steering**: the demoted node's Caddy keeps the domain
and reverse-proxies to a `steer_addr`.

- Shadows advertise `steer_addr` on their replica-status reports
  while still RO (`SMALLCLOUD_PUBLIC_HOST`-derived edge URL, or the
  app's loopback upstream for same-host/LAN deployments); the CP
  stores it on the assignment.
- CP carries `steer_addr` in the demotion directive — both the tunnel
  fast-path and the poll-carried `demotions` row — and keeps
  publishing the promoted node's advertised addr on a `steers` list
  that rides every assignments poll, so a demoted node re-learns or
  updates its proxy target after the fence row closes.
- The demoted daemon validates the addr (plain http(s) URL — no
  userinfo, fragment, or exotic schemes) before it reaches the route
  table, installs `RouteEntry.SteerUpstream`, and renders a
  `reverse_proxy` branch. Invalid or absent addrs fall back to the
  P3b behavior (route deleted, domain dark).
- `ReconcileContainers` skips demoted *and* shadow metas so a kept
  steer route can never resurrect writer containers; `Status` reports
  the steered route honestly.
- DNS/LB cutover and public app-port exposure remain rejected
  alternatives.

### P3 non-goals (explicit)

- Write forwarding / read-your-writes (unchanged from top-level).
- BYO replica_url cross-node specs (needs sealed-spec push — later).
- Automatic failover — P3b ships manual promote + drill receipts;
  automation is a separate ADR after measured split-brain windows.
- Multi-master / conflict-free replication — litestream is
  single-writer by design here.

## Failure modes (declared, not silent)

| Condition | Behavior |
|---|---|
| No `replica_url` / `read_replicas` off | no replica proc; status `no_replica`, deploy unaffected |
| litestream binary missing | status `missing_binary`; primary unaffected |
| Restore fails / replica stale | edge keeps last good generation, marks `stale`; phase-2 lag guard drops it from routing |
| Replica generation older than primary | expected — that's the point; lag metric makes it visible |
| App writes through RO mount | app's problem — contract is `SC_READ_REPLICA=1` ⇒ read-only; templates honor it, arbitrary apps must opt in knowingly |
| Primary down | P3b promotes the shadow to writer (manual promote or drill); P3c (ADR-017) steers the public domain via proxy-handoff on the demoted node's Caddy — if no steer addr was advertised (pre-P3c deploy, invalid addr), the domain goes dark and direct-port access is the fallback |

## Test seams

Same pattern as EXP-E: `SetLitestreamBin` fake script that emits a
fixture restore dir; sync-loop test proves restore→restart-only-on-new-
generation; status test covers declared states. Caddy split test
renders the route and asserts the method matcher (mesh_test pattern).

## Non-goals

- Write forwarding / read-your-writes — edge is strictly stale reads.
- Apps without `replica_url` — nothing to restore from.
- Cross-cloud replica types beyond what litestream already supports
  (litestream config has no lease field through 0.5.x — fencing is the CP fence token per ADR-014, not litestream leasing).
- Replacing the primary — this is a cache tier, not multi-master.
