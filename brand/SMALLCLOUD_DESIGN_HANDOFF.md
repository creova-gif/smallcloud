# SmallCloud — Engineering Handoff

**Classification:** Ready for engineering
**Paper reference:** `19 / Engineering Handoff` (p-K-0) — file `01M8HPGJS1WXFXV2BH9X1C4AHA`, 39 artboards, 82 tokens.

## Ready to build from

- **Tokens:** 82, semantic aliasing → `brand/SMALLCLOUD_DESIGN_TOKENS.json`
- **Type ramp:** 11 steps, 4 families (Space Grotesk / Inter / JetBrains Mono / Instrument Serif italic for emphasis)
- **Status system:** 6 states · glyph + word + tint/deep pair — never color alone
- **Components:** full registry → `SMALLCLOUD_COMPONENT_REGISTRY.md` (core + data/surfaces + infra + state matrix `07c`)
- **Shell:** 240px rail, ⌘K bar, breadcrumbs, 1180px content container
- **Budget UI:** gauge, warn/cap markers, halt flow, type-to-confirm raises; "metered" disclaimer contract
- **Screens:** 39 artboards → `SMALLCLOUD_SCREEN_INVENTORY.md`
- **Journeys:** 8 mapped flows → `SMALLCLOUD_USER_JOURNEYS.md`

## Breakpoints (`10e`)

| Width | Layout |
|---|---|
| ≥1280 | Full rail, 3-col content |
| ≤1024 | Icon-only rail, 2-col cards, stacked forms |
| ≤768 | Single column; tables → card lists |
| ≤480 | Mobile (`10d`); bottom tab bar |

Mutations stay desktop-first: deploy wizard side-by-side ≥1024, stacked below. Type-to-confirm dialogs center with scrim. Touch targets ≥44px.

## Motion (`04b`)

- Easing: standard `cubic-bezier(0.2, 0, 0, 1)`; entrances `cubic-bezier(0, 0, 0.2, 1)`; exits `cubic-bezier(0.4, 0, 1, 1)`.
- Named motions: `fade-lift` (toasts/drawers, 160ms), `count-tick` (spend counter, 80ms), `pulse-dot` (deploying badge, 1.2s loop).
- `prefers-reduced-motion` collapses all named motions to opacity-only.

## Naming + state contract

- release: `build → deploy → canary → stable | failed | halted`
- budget: `ok → warn(80%) → halted(100%)` — no disable path
- node: `healthy | degraded | offline`
- IDs: `rel_<hex4>` · `edge-<region>-<n>` · `<app>.db` · `vol-<app>-data`
- Healthcheck: 200 on `/healthz`; 3× non-200 = failed release (same rule alerts use)

## CLI-only operations (console stays honest)

`sc node register` (daemon handshake), anything requiring local key material. Console shows these as read-only surfaces + a footnote naming the command — never a fake button.

## Decided (ADRs 005–009)

- Canary: 10% default, auto-hold at 2× baseline over 5min, manual promote only — ADR-005
- Metering: container CPU-s + mem-s + Caddy-served bytes, 30s persistence — ADR-006
- No billing surface in v1 — ADR-007
- Single-node truth; no scheduler/rebalance/failover — ADR-008
- Halt = instant Caddy route removal; previews meter into parent cap; logs 30d / audit 90d — ADR-009

**Still open:** restore-drill cadence + owner (ops process, not design).

## Synthetic data notice

All names, amounts, metrics in mockups are illustrative placeholders — never treat any number as a measured result. Recurring dataset: payments-api, docs-site, webhooks-relay, acme-studio, rel_d4f1, edge-fra-1, $18.42/$30 cap.
