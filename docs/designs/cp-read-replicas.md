# CP read replicas — read-only control-plane instances

Status: approved
Gate: this doc precedes implementation (per-phase design-doc gate)
Plan ref: next-wave EXP-B hosted tier; extends ADR-013 state backends

## Problem

PR #11 gave the CP a Postgres `stateBackend`, but the Store still keeps
every collection in memory and only touches the backend on boot
(`Load`) and mutation (`Save`). That means reads already scale — each
CP process serves from RAM — but there is no way to run a *second* CP
process safely: two writers would last-write-wins clobber each other's
whole-snapshot `Save`, and a second process has no path to learn about
writes it didn't make.

The hosted tier needs read replicas: extra CP instances that serve the
console, org/app/billing reads, and status surfaces while all mutations
and tunnel traffic stay on the writer.

## Scope (v1)

1. **Durable version counter.** `cp_state` gains a `__version__` row,
   bumped inside the same transaction as every snapshot `Save` (SQLite
   and Postgres backends). The JSON file backend is single-node and
   returns `ErrUnversioned` — a reader role requires a versioned
   backend, which is honest: file state cannot be shared anyway.
2. **Reader role.** `SMALLCLOUD_CP_ROLE=reader` (default `writer`)
   marks the Store read-only. Reader boot Loads once, then a refresh
   loop polls `Version()` → `Load()`; the version is read *before* the
   load so a save committing mid-refresh can only cause one extra
   reload, never a permanently skipped one (the version travels with
   the snapshot — no torn version/data pair is possible to persist).
3. **Mutation gate.** A reader answers non-GET/HEAD requests with
   `503 {"error": ..., "code": "CP_READ_ONLY"}`. GETs — including
   `/v1/tunnel/poll` — pass through; tunnel queues are in-memory and
   simply stay empty on a reader, so polls return no tasks. Operators
   route mutations and `/v1/tunnel/*`, `/v1/relay/*`, webhook paths to
   the writer at the LB.
4. **Refresh knob.** `SMALLCLOUD_CP_REFRESH_MS` (default 2000) sets the
   poll interval — replica lag is bounded by one interval plus load
   time, and `/healthz` reports `role` + `state_version` so lag is
   observable.

## Explicitly deferred

- **Multi-writer CP** — two writers on one Postgres still clobber.
  Read replicas are strictly one-writer; fencing/leases are a
  separate decision if active-active ever lands.
- **Streaming change feed** — polling is the v1 contract; LISTEN/NOTIFY
  or a WAL tail can replace it without API changes.
- **CP state in Litestream** — Postgres is the multi-instance engine;
  Litestream remains the app-DB replication path (EXP-E).

## Design

### `cp/store.go`

- `versionedBackend` optional interface: `Version() (int64, error)`.
  Implemented by `sqliteBackend` and `postgresBackend` via a shared
  `cpVersion(db)` helper; `jsonFileBackend` does not implement it.
- `Save` bumps `__version__` in the same tx:
  `INSERT INTO cp_state(key,value) VALUES ('__version__','1')
   ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER)+1 AS TEXT)`.
  Unknown keys are already ignored by `Load` (it walks
  `snapshotKeys`), so the row needs no schema or decode changes.
- `Store.Refresh()` — `Version()` → compare `s.version` → `Load()` →
  `applyPersisted()` under `s.mu`. `load()` is refactored to share
  `applyPersisted`; in-memory-only machinery (tasks/queues/results)
  is untouched by construction.
- `Store.IsReadOnly()` reports the role; `NewStoreFromEnv` parses
  `SMALLCLOUD_CP_ROLE` and refuses `reader` on unversioned backends.

### `cp/server.go`

`Handler()` wraps the mux: when `store.IsReadOnly()` and the method is
not GET/HEAD → 503 `CP_READ_ONLY`. `/healthz` stays GET and gains
`role`/`state_version` fields (additive JSON, probes unaffected).

### `cli/cmd/smallcloud-cp/main.go`

Reads `SMALLCLOUD_CP_ROLE` + `SMALLCLOUD_CP_REFRESH_MS`; reader mode
logs the role at boot and runs a ticker calling `store.Refresh()`
until shutdown. Refresh errors are logged, never fatal — a replica
that falls behind keeps serving its last good snapshot (stale reads
beat no reads; the version field shows the lag).

## Test seams

- Two `Store`s over one SQLite file: writer mutates + persists, reader
  `Refresh()` observes the new version and data; reader `Refresh()`
  with no writes is a no-op.
- Version monotonicity across Save calls and across reopen.
- `CP_READ_ONLY` gate: POST → 503, GET → 200 on a reader store.
- Postgres variant gated on `SMALLCLOUD_CP_TEST_PG_DSN` like the
  existing round-trip test.

## Non-goals / failure modes

- Reader with unreachable backend keeps serving stale state; healthz
  version stops advancing — alert on that, don't fail the process.
- `reader` + `SMALLCLOUD_CP_STORE=json` (or unset) → startup error,
  not a silent downgrade to an unversioned refresh loop.
