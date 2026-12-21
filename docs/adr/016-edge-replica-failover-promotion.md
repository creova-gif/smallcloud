# ADR-016: Edge read replicas P3b — fenced failover promotion (manual + drill)

- **Status:** Accepted
- **Owner:** Justin Mafie

## Context

P3a (ADR-014) places routeless RO shadow replicas on other daemons.
P3b is the failover half: when the primary is lost, an edge replica
must be promotable to writer — the split-brain surface the design doc
(gated on P3a soak, now satisfied by the staging two-daemon soak)
flags as needing CP arbitration, mandatory demotion, and drill-first
receipts.

litestream 0.5.x has no config-level lease/fencing, so fencing is
entirely ours. The primitive that makes promotion cheap: the shadow
already holds a fully restored DB at a known host path, the same
image source, and the same replica_url — promotion is a config flip,
not a restore-from-scratch.

## Decision

**CP-issued fence token + poll-carried demotion + want-confirmed
promotion.** All authority stays with CP; daemons only ever obey
directives it issues.

### CP (`cp/replica.go`)

- `POST /v1/apps/{org}/{app}/promote` (account-authed, `{drill?:bool}`)
  looks up the `replica_assignments` row for org/app:
  - No row → 404. Row already `fenced`/`promoted` → 200 idempotent.
  - Primary heartbeat fresh (`daemonOnlineLocked`, <90s) and not a
    drill → 409. `drill:true` bypasses — that is the point of a drill.
  - Otherwise mint `fence_<rand>`, set `state=fenced`, `fence_token`,
    `fenced_at`, `drill`, `prev_primary_daemon`. Persist.
- **Demotion channel:** the assignments poll response gains
  `demotions:[{org,app,fence_token}]` for rows where the polling
  daemon is `prev_primary_daemon` and `demoted_at` is unset. Every
  linked daemon polls this endpoint (not just `edge_reads` daemons) —
  a fenced primary must hear its demotion even without the replica
  capability.
- **Promotion confirmation is want-carried:** the promoted daemon's
  next replica-wants post includes the app want with
  `fence_token` echoed from its meta. CP confirms
  `state=fenced → promoted` only when the want comes from
  `replica_daemon` *and* the token matches — a stale or spoofed want
  cannot confirm.
- **Demotion ack** rides the same wants channel: the demoted primary
  posts `demoted:[{org,app}]` once `meta.Demoted` is set (and again
  each report until acked — idempotent). CP stamps `demoted_at`.
  The assignment row closes — `FailoverReceipt` written
  (fence→promote→demote timestamps, `split_brain_window_ms =
  demoted_at - fenced_at`), row deleted — only when the *second* of
  {promotion confirm, demotion ack} lands, in either order. An early
  ack (the common drill case: the tunnel demote lands in ms, long
  before the edge's next poll) must not delete the fence row — the
  edge would never see `state=fenced`, its shadow would be torn down
  by the assignment sweep, and the app would be left with no writer.
  The promoted node's fresh want then auto-assigns a *new* replica —
  possibly the just-demoted daemon, which transitions shadow→replica
  through the normal P3a path.
- **Reconcile rule:** a fenced/promoted row survives want-mismatch,
  spec drift, health-status reports, and a demotion ack until both
  halves of the cycle land — it exists to deliver the fence to the
  edge and the demotion to the primary. It dies when the second half
  arrives. A row whose edge never confirms leaks bounded (one per
  app) — the same accepted bound as "app deleted while fenced".
- **Fast path:** promote also enqueues a tunnel task
  `POST /v1/internal/demote` to the previous primary (best-effort,
  ~15s). When the primary is alive-but-partitioned (the drill case)
  demotion lands in milliseconds; when it is truly dead the poll
  path is the backstop and `split_brain_window_ms` honestly measures
  the detection window.
- `GET /v1/apps/{org}/{app}/failover` returns persisted receipts
  (cap 50) — the drill/evidence surface.

### Daemon — promotion (`daemon/edge_promote.go`)

On seeing an assignment row `state∈{fenced,promoted}` with a
`fence_token`:

1. `EdgeReplicaSupervisor.Halt(key)` — stops the restore loop and RO
   container, marks state `halted`, **keeps the restored DB file and
   rendered yml** (Remove would delete the live DB).
2. Start the app container RW: same AppDir/image inputs, same port
   (RO container already stopped), `SQLiteReadOnly=false`, env
   *without* `SC_READ_REPLICA`, release ID `promoted-<sha>`.
3. Start `litestream replicate` (LitestreamSupervisor) against the
   restored host DB path → same `replica_url` + managed creds. The
   replica_url becomes the new source of truth for every node.
4. `router.SwapRoute` when the spec carried a domain — best-effort;
   traffic steering/DNS remains a separate milestone, so a missing
   domain degrades to port-reachable, audited honestly.
5. Meta flip: `Shadow=false`, `Promoted=true`, `PromoteFence=token`,
   `PromotedDBPath=<restored host path>`, `Repo` recorded (shadow
   deploys now persist it so the promoted want can advertise a
   fetchable ref). `Releases["promoted-<sha>"]` snapshot for boot
   reconcile. Audit `edge_promoted`.

### Daemon — demotion (`daemon/demote.go`)

On a `demotions` poll row or tunnel `POST /v1/internal/demote`:

1. Stop active+standby containers, `router.DeleteRoute` (writes can
   no longer arrive), `stopReplica` (litestream child).
2. Best-effort bounded `litestream restore` over the app's rendered
   yml into the primary DB path — the demoted node holds a fresh
   copy for any future failback, and never resumes writes.
3. `meta.Demoted=true` (+ fence token for audit), persist, audit
   `edge_demoted`, trigger an immediate wants report so the ack
   reaches CP without waiting a full interval.

`Demoted` is sticky: `ReconcileReplicas`, `ReconcileContainers`,
`edgeReplicaInputs`, and the wants snapshot all honor it — a returning
daemon never restarts the writer or re-advertises the want. Only a
fresh deploy or a future failback command clears it.

### Promoted-node boot path

`PromotedDBPath` redirects litestream + container sqlite host-path
resolution to the restored edge file; `edgeReplicaInputs` refuses
`Promoted` metas so the node never re-enters RO-replica mode against
its own writer. `Releases["promoted-<sha>"]` lets
`ensureReleaseRunning` rebuild the exact spec.

## Alternatives Considered

- **litestream lease/fencing:** unavailable — no config-level lease
  through 0.5.x (confirmed during P3a; only the Go library API has
  `Lease` on replicas).
- **Automatic failover:** rejected for v1 — the design doc requires
  measured split-brain windows first; `drill:true` + receipts produce
  exactly that evidence.
- **Daemon-to-daemon promotion authority:** rejected — a compromised
  or buggy edge must not be able to seize write authority; only CP
  arbitrates, and the fence token binds promotion to a specific
  assignment generation.
- **Immediate synchronous demote via tunnel only:** rejected as sole
  channel — a dead primary cannot be reached; poll-carried demotion
  is the durable backstop that bounds the window by report latency.

## Consequences & Failure Modes

| Condition | Behavior |
|---|---|
| Primary truly dead | Fence issued; edge promotes on next poll (≤30s); old primary demotes whenever it returns (poll backstop); window = measured `split_brain_window_ms` |
| Primary alive (drill) | Tunnel demote lands in ms; window ≈ poll+apply latency |
| Edge never confirms | Row stays `fenced` (even after the primary's ack — the row only closes on promotion confirm); re-promote is idempotent (same token returned); no automatic retry storm; bounded one-row leak per app |
| Promoted node dies mid-promote | Meta flip happens only after container+replicate start; partial failure audits `edge_promote_failed` and retries next poll (fence-claimed flag prevents audit spam) |
| Demotion ack never arrives | Row stays closing — honest "awaiting demotion" state; receipt written when the ack finally lands (or never, if the primary never returns) |
| App deleted while fenced | Closing row persists (no meta to ack from); bounded to one row per app, visible in state |
| Old primary lacks `edge_reads` | It demotes but is never re-assigned as replica; stays `Demoted` until redeploy — documented |
| Traffic steering | NOT in scope — promoted app is reachable on its port/route; DNS/LB cutover is the deferred traffic-steering milestone |
| Failback | NOT in scope — return to the old primary is a fresh deploy or a future promote-back command |

Split-brain bound: writes can only be accepted by the old primary
until its demotion completes; the fence prevents *new* promotions
racing, and the want-confirm prevents phantom promotion. The residual
window is exactly what `split_brain_window_ms` measures per failover.
