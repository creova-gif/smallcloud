# ADR-013: CP state backend seam — JSON default, SQLite dogfood, Postgres-ready
- **Status:** Accepted
- **Owner:** Justin Mafie

## Context

`cp/store.go` persisted the whole CP snapshot to a single JSON file
(ADR-010 accepted this at single-CP scale: "the swap is contained to
`cp/store.go`"). The backlog's scale item called for CP→Postgres, but the
design doc prefers SQLite+Litestream (dogfooding the product's own
replication story) and Postgres only if multi-writer is needed on day 1.
A single CP instance is still single-writer, so the correct increment is
the seam plus the dogfooded engine — not a premature Postgres migration.

## Decision

Extract a two-method `stateBackend` interface (`Load`/`Save` of the
existing `persisted` snapshot) inside `cp/store.go`:

- `jsonFileBackend` — the original atomic tmp+rename snapshot (default,
  unchanged behavior).
- `sqliteBackend` — same snapshot, one JSON blob per collection under a
  `cp_state(key, value)` table, WAL mode, single connection (writes are
  already serialized by `Store.mu`). Selected via
  `SMALLCLOUD_CP_STORE=sqlite[:path]`; unknown values are a hard error —
  a typo must never silently downgrade durability.

The `Store` keeps all collections in memory; reads, auth, and the tunnel
machinery are untouched. `persistLocked` now surfaces backend failures on
stderr instead of dropping them silently.

## Alternatives Considered

- **Postgres now**: correct at multi-instance scale but needs a live
  database to verify against; untested-on-arrival code is worse than a
  clean seam. Revisit when a second CP replica or edge-read requirement
  actually appears.
- **Normalized SQLite tables**: real schema work across every Store
  method; the blob-per-collection layout keeps the swap contained and is
  a stepping stone (keys already map 1:1 to future tables).
- **bbolt**: smaller dep but a second KV paradigm; SQLite matches the
  design doc and Litestream can replicate the file as-is later.

## Consequences & Failure Modes

- WAL files (`-wal`, `-shm`) sit beside the DB — include them in backups
  or rely on Litestream checkpoints.
- Single-writer semantics are unchanged: two CP processes on one SQLite
  file still race at the application level (POSIX locks help but the
  Store has no leader election). Multi-instance requires the Postgres
  backend or external locking — documented, not solved here.
- `modernc.org/sqlite` is pure Go (no cgo), ~1 dep tree addition; the
  binary grows but stays static.

## Update (2026-12-04)

`postgresBackend` has since landed on the same seam:
`SMALLCLOUD_CP_STORE=postgres://dsn` (pgx via `database/sql`) stores the
identical `persisted` snapshot as JSON blobs in `cp_state(key, value)`
with the same per-save transaction. The "Postgres now" alternative below
was revisited once a real Postgres target existed to verify against
(env-gated round-trip test: `SMALLCLOUD_CP_TEST_PG_DSN`). Writes remain
serialized by `Store.mu` — Postgres buys shared-state durability and
future CP replicas, not intra-process concurrency.

## Update (2026-12-05)

Read replicas landed on the same seam
(`docs/designs/cp-read-replicas.md`): `SMALLCLOUD_CP_ROLE=reader` marks a
Store that serves GETs from memory and refreshes via `Store.Refresh()`
polling the `__version__` row that every `Save` bumps in-transaction.
Reader+`json` is a startup error — file state cannot be shared. The
"Postgres now" alternative below is now the multi-instance path: one
writer + N readers on a shared Postgres (or Litestream-shipped SQLite).
