# EXP-E — Litestream process lifecycle

Status: approved
Gate: this doc precedes implementation (per-phase design-doc gate)
Plan ref: next-wave EXP-E + line-111 delegation ("actually run/manage Litestream
first; then CAS-lease config, failover-drill RPO proof")

## Problem

`litestream.yml` is a generated heredoc in the bundle manifest — nothing ever
launches the binary. The plan's "<1s RPO" claim is currently unbacked: no
process, no health, no measured replication.

## Scope (v1)

1. **Supervised process per app.** The daemon runs
   `litestream replicate -config <per-app yml>` as a supervised child for every
   app whose config carries `[storage] replica_url`. Restart-on-exit with
   bounded backoff; stop on `DeleteApp`; recreate on boot from persisted
   `appMeta` (same pattern as the preview reaper).
2. **Replica fencing.** Litestream's config schema has no `lease` field
   through 0.5.x — distributed leasing exists only in its Go library API
   (litestream#617 stayed draft; the config key is rejected as
   "unrecognized" at runtime). An earlier revision emitted a `lease:`
   stanza that litestream ignored with a warning; removed once verified
   against the pinned binary. Replica fencing is therefore CP-side
   (ADR-014 fence token), not litestream leasing — a known gap vs the
   original EXP-E assumption, surfaced by the P3a soak.
3. **Health surface.** `GET /v1/status` gains `litestream`:
   `{state: running|stopped|missing_binary|no_replica|backoff, restarts,
   replica_url, last_error}`. `missing_binary`/`no_replica` are declared
   states, not failures — metering-style alarm honesty.
4. **RPO drill.** `POST /v1/drill` (org, app) + `smallcloud drill`:
   stops the app container, runs `litestream restore` of the newest replica
   generation into a temp dir, measures the replica's last-write timestamp
   vs. the stop timestamp, and emits an **RPO receipt**
   (`{rpo_bound_ms, replica_lag_ms, lost_writes_estimate, drill_at}`) —
   audited `litestream_drill`. The receipt is the measured proof the plan's
   "0 data loss" claim needs.

## Explicitly deferred

- **Edge reads** (serving reads off remote replicas) — remote serving is
  hosted-plane work, belongs with EXP-B.
- **GCS leases** — needs generation-match preconditions; S3-only for now.
- Managed replica buckets — EXP-B (managed Litestream buckets).

## Design

### `daemon/litestream.go`

- `LitestreamSupervisor` — map `tenantKey → *replicaProc` under its own mutex.
  `Start(orgID, appName, spec ReplicaSpec)` / `Stop(key)` / `Status(key)` /
  `Shutdown()`. Child spawn via `exec.CommandContext`; an exit watcher
  re-launches with exponential backoff (250ms → 30s cap, reset after 60s
  clean run) and audits `litestream_restart` after the first restart.
- Binary resolution: `SMALLCLOUD_LITESTREAM_BIN` → `litestream` on PATH →
  `missing_binary` state (never blocks deploy — replication is best-effort
  supervision, the app runs without it).
- Config generation moves here from `cli.go`'s heredoc: one
  `renderLitestreamYML(dbPath, replicaURL, syncMs)` used by both the bundle
  manifest and the supervisor. Emitted under
  `<stateDir>/litestream/<org>/<app>.yml`; `lease: {type: s3}` appended only
  for `s3://` URLs. The DB path goes through `resolveHostSQLitePath` — the
  container path vs host path mapping already exists.
- Wire-up: `DeployWithSource` calls `StartReplica` after the route swaps
  (needs `replica_url` from config); `DeleteApp`/`Shutdown` stop; `LoadState`
  boot path restarts replicas for persisted metas that declare a
  `replica_url`.

### Drill

`d.Drill(orgID, appName)`:
1. Snapshot `appMeta` + running release.
2. Stop the app container (`runtime.Stop`).
3. Newest replica = latest `storage.SyncWAL` snapshot OR `litestream restore`
   output dir — measure `replica_lag = stopped_at − last_replica_write`.
4. Restart the container (drill must leave the app running — receipt carries
   `restored: true` only if it really restarted).
5. Receipt → audit + JSON response. `lost_writes_estimate` is derived from
   WAL bytes after the replica timestamp when readable, else `unknown`.

### Status

`AppStatus.Litestream *ReplicaStatus` — mirrors `metering_stale`:
a declared state field, not a log scrape.

## Test seams

`SetLitestreamBin(path)` (or env) + a fake shell-script binary that records
argv and sleeps — proves spawn/restart/stop without litestream installed.
Drill test uses the fake to emit a restore dir with a fixture timestamp.

## Non-goals / failure modes

- Missing binary or unset `replica_url` → declared status, deploy unaffected.
- Replica spawn crash-loop → backoff + `litestream_restart` audit + `backoff`
  status; app keeps serving.
- Drill on an app with no replica → 409 `NO_REPLICA`, not a fake receipt.
