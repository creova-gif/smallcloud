# SmallCloud — Deployment UX

**Classification:** Approved design
**Paper reference:** `11 / Blue-Green & Canary` (p-C-0)

## Model
Every deploy produces a release `rel_<id>`: build → health check → traffic. Only one release writes at a time (single-writer note in UI).

## Traffic split
Stable vs candidate shown as one proportional bar: stable (evergreen) vs candidate (azure) with exact % — same vocabulary as `sc releases`.

## Canary
- Slider sets candidate % (0–100). Production changes require confirmation.
- Auto-hold: error-rate threshold breaches hold the canary and block promote until cleared — surfaced as a stated reason, not silent disable.
- Rollback is one click/command, instant restore of stable.

## Release cards
rel id · status badge · traffic % · error rate · deploy age · actions (promote/rollback/logs). Errors surface adjacent to the release that caused them.

## Deploy log events
`deploy` `health` `route` `alert` `action` — colored level word + glyph, mono timestamps.
