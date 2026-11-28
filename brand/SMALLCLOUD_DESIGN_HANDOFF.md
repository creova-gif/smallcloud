# SmallCloud — Engineering Handoff

**Classification:** Ready for engineering
**Paper reference:** `19 / Engineering Handoff` (p-K-0)

## Ready to build from
- Tokens: 82, semantic aliasing → `brand/SMALLCLOUD_DESIGN_TOKENS.json`
- Type ramp: 11 steps, 4 families, usage rules
- Status system: 6 states · glyph + word + tint/deep pair
- Components: buttons, inputs, tabs, badges, budget bars, alert cards, dialogs (registry)
- Shell: 240px rail, ⌘K bar, breadcrumbs, 1180px content container
- Budget UI: gauge, warn/cap markers, halt flow, type-to-confirm raises

## Concept — needs product decisions
| Item | Open question |
|---|---|
| Canary policy | default %, auto-hold rules, promote criteria |
| Budget metering | what counts toward cap (egress? CPU-hrs? proxy metering?) |
| Restore drills | cadence + who triggers |
| Multi-node | scheduling is concept only — single-node is v1 truth |
| Billing | none exists — spend = metered estimate, labeled as such |

## Naming + state contract
release: build → deploy → canary → stable | failed | halted
budget: ok → warn(80%) → halted(100%) · node: healthy | degraded | offline
IDs: `rel_<hex4>` · `edge-<region>-<n>` · `<app>.db` · `vol-<app>-data`

## Synthetic data notice
All names, amounts, metrics in mockups are illustrative placeholders — never treat any number as a measured result.

## Open questions
· Does halt reject at Caddy or drain first? · Team roles beyond owner/member? · Do preview apps share the parent cap? · Log retention default — 7d or 30d?
