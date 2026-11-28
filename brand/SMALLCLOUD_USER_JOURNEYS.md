# SmallCloud — User Journeys

**Classification:** Concept exploration

## J1 — First deploy (new user, CLI-first)
`sc init` (detect runtime, name app) → `sc deploy` (build → health check → live) → open console → see app + budget panel. Success signal: live URL + visible cap control in same session.

## J2 — Ship a risky change (canary)
`sc deploy` → release enters canary at 10% → observe error rate in console → either `sc promote` or `sc rollback`. Console shows split bar, per-release error rate, and a hold reason when promote is blocked.

## J3 — Approaching the cap
App hits 80% → warning badge (nav + app page + toast) → owner raises cap via type-to-confirm → or does nothing → 100% → halt state page replaces app traffic → resume after raise/reset. Every step names the consequence.

## J4 — Something is on fire at 3am
Alert (webhook/email) → console: alert card says what/where/severity → one click to log stream + affected release → rollback action adjacent. Keyboard-operable end to end.

## J5 — Restore data
Storage → pick app db → PITR timeline → restore to **new** volume → verify → swap mount → rollback = swap back. Restore is never a one-click overwrite.
