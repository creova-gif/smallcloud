# ADR-011: Daemon↔CP State Synchronization — Acknowledged vs Self-Healing Channels
- **Status:** Accepted
- **Owner:** Justin Mafie

## Context

The hosted control plane added several daemon→CP report channels —
binding events, metering events, the managed-bucket fetch — that were
fire-and-forget. Live e2e surfaced the failure modes: a CP restart lost
the webhook repo index (`unbound_repo` on real pushes); a dropped
metering delta was spend gone forever; a CP hiccup at tunnel start left
deploys without a managed `replica_url` until daemon restart; and a
dying stale daemon overwrote a fresh `state.json` silently. Separately,
several CLI commands had remote-client code paths but were missing from
the `SMALLCLOUD_DAEMON_URL` allowlist, so they wrote `state.json`
behind the running daemon's back.

## Decision

**Every cross-process channel is either request-acknowledged or
self-healing — nothing is fire-and-forget.**

- Relay tasks are acknowledged by construction: CP→daemon work travels
  as long-poll tasks whose results POST back (`/v1/tunnel/respond`).
- Daemon→CP reports reconcile periodically instead of replaying events:
  - `bindings_snapshot` — the daemon sends its full repo set on tunnel
    start and every 2 minutes; CP `ReplaceBindingsFor` swaps that
    daemon's index entries wholesale, healing missed adds *and* removes.
  - Metering reports cumulative `total_usd` + `billing_month`; CP
    upserts per (org, app, month) — a monotone total supersedes earlier
    partial deltas, so a dropped report heals on the next one.
  - The managed-bucket fetch retries every 30s on the tunnel's context
    until it lands.
- The `SMALLCLOUD_DAEMON_URL` allowlist is the single guard against
  dual writers: every mutation-capable CLI command is listed there so
  its remote-client path executes against the daemon API rather than
  `state.json`.
- `LoadState` records the state's write signature at boot; `persistNow`
  emits a `state_external_write` audit event when another writer
  touched `state.json` since the daemon's last write. Last-writer-wins
  stays (single-writer by design) but is no longer silent.
- Enforcement cannot hide spend: when a `RecordSpend` delta trips the
  budget breaker, the applied spend persists and reports *before* the
  error surfaces — capping never erases the cap-crossing bill (or the
  halt flag) on restart.

## Alternatives Considered

- **Per-event replay queues** — heals missed adds but not removes, and
  adds durable-queue complexity to both processes for no ordering
  guarantee the callers need.
- **CRDTs / vector clocks** — correct but disproportionate: each side
  is already a single writer for its own records.
- **CP polls the daemon for truth** — inverts the dial-out model; the
  whole point of the tunnel is that the daemon may sit behind NAT.

## Consequences & Failure Modes

- Worst-case staleness is bounded: ~2 min for the repo index, one
  metering interval for spend, 30s for a managed bucket.
- Duplicate reports are idempotent by construction (set replacement,
  upsert) rather than by dedup bookkeeping.
- `state_external_write` makes the dual-writer bug class observable in
  the audit stream instead of corrupting silently.
