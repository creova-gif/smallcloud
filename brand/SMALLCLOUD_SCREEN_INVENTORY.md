# SmallCloud — Screen Inventory

**Classification:** Approved design (all listed screens)
**Paper file:** `01M8HPGJS1WXFXV2BH9X1C4AHA` — 39 artboards, all native editable frames, screenshot-verified.

## Console (p-B-0)

| # | Screen | Artboard | Covers |
|---|---|---|---|
| 10 | Overview | `10 / Console — Overview` | App grid, KPI strip, rail nav, ⌘K bar |
| 10a | Applications — list | `10a / Applications — List` | Table w/ per-app spend vs cap |
| 10b | Onboarding | `10b / Onboarding` (`1NC-0`) | 4-step first-deploy journey + empty-state checklist |
| 10c | Offboarding | `10c / Offboarding` (`1ND-0`) | Type-to-confirm delete, export-first, t+0/72h/30d timeline |
| 10d | Mobile 390px | `10d / Mobile` (`1PQ-0`) | Three phones — apps, spend, logs; read-oriented |
| 10e | Tablet 834px | `10e / Tablet` (`1Z0-0`) | Collapsed icon rail + breakpoint rules card |
| 10f | App detail | `10c / App Detail` | Releases, split, budget, log |
| 10g | Settings & secrets | `10d / Settings & Secrets` | Org, tokens, masked env secrets |
| 10h | Onboarding — empty | `10e / Onboarding — Empty` | First-run console |

## Deployments (p-C-0)

| # | Screen | Artboard | Covers |
|---|---|---|---|
| 11 | Blue-green & canary | `11 / Blue-Green & Canary` | Split bar, release cards, slider, rollback |
| 11b | Deploy — configure | `11b / Deploy — Configure` (`1BI-0`) | 5-step wizard, form + live `smallcloud.toml` preview |
| 11c | Preflight & deploy | `11c / Preflight & Deploy` (`1BJ-0`) | 6 checks, progress, streaming log, auto-rollback, live/verify |

## Infrastructure (p-E-0)

| # | Screen | Artboard | Covers |
|---|---|---|---|
| 13 | Storage & recovery | `13 / Storage & Recovery` | Snapshots, PITR, restore-to-new-volume |
| 13b | Domains & routing | `13b / Domains & Routing` | Domains, TLS status, route table |
| 13c | Nodes | `13c / Nodes` (`1H2-0`) | Node table + read-only detail; `sc node register` footnote |

## Budget & observability

| # | Screen | Artboard | Covers |
|---|---|---|---|
| 12 | Budget circuit breaker | `12 / Budget Circuit Breaker` (p-D-0) | Gauge, warn/cap markers, halt flow, raise confirm |
| 14 | Observability | `14 / Observability` (p-F-0) | Logs, metrics, healthcheck feed |
| 14b | Alerts & SLOs | `14b / Alerts & SLOs` (`20F-0`) | Rule table, firing card, SLO card, channels |

## Marketing (p-G-0)

| # | Screen | Artboard | Covers |
|---|---|---|---|
| 15 | Hero | `15 / Marketing — Hero` | Above fold |
| 15b | Features | `15b / Marketing — Features` | Feature grid |
| 15c | Pricing | `15c / Marketing — Pricing` | Tiers + honest notes |
| 15d | Below fold | `15d / Below Fold` (`1RT-0`) | How-it-works, honest-limits band, CTA, footer |
| 15e | Feature — budget protection | `15e / Feature — Budget Protection` (`224-0`) | Cap lifecycle page w/ meter mock |
| 15f | Docs landing | `15f / Docs Landing` (`225-0`) | Quickstart + section grid, ⌘K search |
| 15g | Security & trust | `15g / Security & Trust` (`226-0`) | In-place / in-progress / your-responsibility |

## System boards

| # | Board | Location | Covers |
|---|---|---|---|
| 04 | Logo system | p-5-0 | Mark, lockups |
| 04b | Usage rules & motion | `04b` (`1TE-0`) | Clearspace, misuse, easing, named motions |
| 07 | Core components | p-8-0 | Controls + forms |
| 07b | Data & surfaces | `07b` (`1JP-0`) | Table, palette, log, chart, drawer, progress |
| 07c | Interaction states | `07c` (`1V9-0`) | Full state matrix |
| 08 | Infra components | p-9-0 | Badges, gauges, cards |
| 09 | App shell | p-A-0 | 240px rail, ⌘K, breadcrumbs, 1180px container |
| 16 | CLI & DevEx | p-H-0 | Command surface |
| 19 | Engineering handoff | p-K-0 | Token/state contract |

## Breakpoints

≥1280 full rail · ≤1024 icon rail + 2-col · ≤768 single column, tables→cards · ≤480 mobile (10d). Specimen: `10e`.

## Out of scope

Billing UI (none exists — spend is a metered estimate, labeled as such), multi-node scheduling (concept only), docs article pages.
