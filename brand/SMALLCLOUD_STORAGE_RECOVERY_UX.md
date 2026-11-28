# SmallCloud — Storage & Recovery UX

**Classification:** Approved design
**Paper reference:** `13 / Storage & Recovery` (p-E-0)

## Stack truth
Per-app SQLite + Litestream replication to object storage. `sc backup` / `sc restore-bundle` exist; the UI mirrors those semantics.

## Status model
`✓ REPLICATED` (lag <1s) · `▲ LAG <n>` with a Diagnose path · `✗ UNPROTECTED`. Replication ≠ tested recovery — the UI states this.

## Restore flow — deliberately 3 steps
1. Pick point-in-time on the Litestream PITR timeline.
2. Restore to a **new volume** — never overwrite live in one step.
3. Verify integrity → swap mounts. Rollback = swap back.

Type-to-confirm on any mount swap.

## Verified rule
"Verified" only ever means *restored and checked* — the UI surfaces last-successful-restore timestamp and offers restore drills.
