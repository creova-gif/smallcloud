# SmallCloud — User Journeys

**Classification:** Concept exploration → screens designed
Each journey maps to verified artboards; screens referenced by `SCREEN_INVENTORY` number.

## J1 — First deploy (new user, CLI-first)

`sc init` (detect runtime, name app) → `sc node register` (CLI-only; daemon needs local handshake) → `sc deploy --config smallcloud.toml` → console opens on success → app tile + budget panel visible in same session.

- **Screens:** `10b` Onboarding (4-step checklist: install → register → deploy → verify), `10` Overview.
- **Success signal:** live URL + visible cap control in one session. Empty-state checklist persists until each step is real — not a dismissable tour.
- **Designed target:** ~8 min first deploy on a fresh VPS (docs `15f`).

## J2 — Ship a risky change (canary)

`sc deploy` → release enters canary at 10% → observe per-release error rate in console → `sc promote` or `sc rollback`.

- **Screens:** `11` Blue-green & canary (split bar, slider, per-release cards), `11c` preflight.
- **Rules:** auto-hold blocks promote with a stated reason — never a silent disable. Rollback is one click/command, instant restore of stable.

## J3 — Approaching the cap

App hits 80% → warning badge (nav + app row + toast + email/webhook) → owner raises cap via type-to-confirm → or does nothing → 100% → halt state page replaces traffic → resume after raise or monthly reset.

- **Screens:** `12` Budget circuit breaker, `14b` firing alert card, `15e` feature page.
- **Rules:** every step names the consequence. Halt frame is honest — "the guarantee working, not an outage." No disable-cap path exists anywhere.

## J4 — Something is on fire at 3am

Alert (email/webhook, HMAC-signed) → console alert card says what/where/severity → one click to log stream + affected release → rollback adjacent. Keyboard-operable end to end.

- **Screens:** `14` Observability, `14b` Alerts & SLOs, `11` release cards.
- **Rules:** every alert resolves to an action. SLO figures are self-reported (daemon healthchecks + route logs) and labeled as such.

## J5 — Restore data

Storage → pick app db → PITR timeline → restore to **new** volume → verify → swap mount → rollback = swap back.

- **Screens:** `13` Storage & recovery.
- **Rules:** restore is never a one-click overwrite. "Verified" backup ≠ tested restore — UI never conflates them.

## J6 — Offboard / delete account

Settings → delete account → export-first prompt (data export offered before anything destructive) → type account name to confirm → timeline: t+0 disable, 72h hold (recovery window), 30d purge.

- **Screens:** `10c` Offboarding.
- **Rules:** consequence timeline shown before confirmation. Export is offered, not forced.

## J7 — Add a node

`sc node register` on the target machine (CLI-only — daemon handshake + key exchange can't happen in a browser) → node appears in Nodes table → heartbeat begins.

- **Screens:** `13c` Nodes — placement read-only in console by design; footnote names the CLI path.
- **Rules:** console never pretends it can provision the node.

## J8 — Check in from a phone

Open console on mobile → read-only-oriented overview: app statuses, spend vs cap, recent log lines. Mutations (deploy, cap raise, delete) defer to desktop or CLI.

- **Screens:** `10d` Mobile 390px, `10e` Tablet 834px.
- **Rules:** touch targets ≥44px; type-to-confirm dialogs center with scrim; spend disclaimers retained.
