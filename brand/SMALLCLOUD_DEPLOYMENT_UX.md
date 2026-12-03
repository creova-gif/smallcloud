# SmallCloud — Deployment UX

**Classification:** Approved design
**Paper reference:** `11 / Blue-Green & Canary` (p-C-0), `11b / Deploy — Configure` (`1BI-0`), `11c / Preflight & Deploy` (`1BJ-0`)

## Model

Every deploy produces a release `rel_<hex4>`: build → health check → traffic. Only one release writes at a time — the UI carries a single-writer note (SQLite store, serial writes) rather than hiding it.

## Deploy wizard (11b → 11c)

Five steps: **app → routing → resources → environment → review**.

- Left column is the form; right column is a live-generated `smallcloud.toml` preview — what you see is what the daemon gets. The TOML is never hidden behind a "generate" click.
- Resources: CPU/memory tiers with honest labels; env vars entered masked.
- Review step runs **6 preflight checks** (e.g., healthcheck path set, port free, TLS reachable, cap set, image builds, config valid). Each row is pass ● or fail ✕ + fix hint — failures link to the fix, not just the symptom.

## Deploy progress & failure (11c)

- Streaming build/deploy log in the forest log viewer; step rail shows current stage.
- On healthcheck failure: **auto-rollback to stable is the default**, stated in the UI before deploy starts — no surprise.
- Live state ends with a verify panel: URL, TLS status, first `/healthz` 200.

## Traffic split

Stable vs candidate shown as one proportional bar: stable (evergreen) vs candidate (azure) with exact % — same vocabulary as `sc releases`.

## Canary

- Slider sets candidate % (0–100). Committing a split change to production requires confirmation.
- Auto-hold: error-rate threshold breaches hold the canary and block promote until cleared — surfaced as a stated reason, not silent disable.
- Rollback is one click/command, instant restore of stable.

## Release cards

`rel id` · status badge · traffic % · error rate · deploy age · actions (promote/rollback/logs). Errors surface adjacent to the release that caused them.

## Release state machine

`build → deploy → canary → stable | failed | halted`. Failed and halted keep the release in the list (dimmed) — history is not deleted.

## Deploy log events

`deploy` `health` `route` `alert` `action` — colored level word + glyph, mono timestamps.

## Healthcheck contract

App must answer 200 on `/healthz`; 3 consecutive non-200s = failed release. This is the same contract the alert rules use — one definition, everywhere.
