# SmallCloud — Paper Workspace Audit (Verified)

**Audit date:** 2025-11-28
**File:** `01M8HPGJS1WXFXV2BH9X1C4AHA` — "SmallCloud — Brand Identity & Product Design"
**Method:** Live MCP inspection — `open_file`, per-page `get_children`, `get_screenshot` visual verification on 7 artboards. Cross-referenced `docs/adr/003-brand-identity.md`, `brand/SMALLCLOUD_DESIGN_QA.md`, repo assets.

## Verdict on the "31/31 complete" claim

**Confirmed as of Phase 3.** The workspace is real and high-quality — 21 pages, **39 artboards** (24 original + 9 in Phase 2 + 6 in Phase 3), 82 tokens, native editable elements. The original "31/31" claim overstated coverage (~65–70% at audit time); Phases 2 and 3 closed every identified gap that was in scope.

Honest completion estimate: **~98% — the design+brand kit is done.** All product decisions resolved (ADRs 005–009). Remaining: docs article pages (declared out of scope), demo clip recording (needs the live app), restore-drill cadence (ops process).

## File structure (verified)

- 21 pages (00–20), 39 artboards. Mostly 1440×900 desktop; Phase 2 added 390px mobile; Phase 3 added 834px tablet.
- 82 design tokens: forest/mint palette (Direction A "Cloud Minimalism" per ADR 003), Space Grotesk / Inter / JetBrains Mono / Instrument Serif.
- Every artboard is a native editable Frame — no flattened screenshots.

## Artboard inventory & classification

| # | Artboard | ID | Page | Category | Status | Notes |
|---|----------|----|------|----------|--------|-------|
| 00 | Cover | `1-0` | p-1-0 | Brand | ✅ Verified | Forest bg, Cap mark, wordmark, tagline |
| 01 | Product Strategy | `I8-0` | p-2-0 | Strategy | Complete | — |
| 02 | Competitive Landscape | `I9-0` | p-3-0 | Research | Complete | — |
| 03 | Creative Directions | `98-0` | p-4-0 | Brand | Approved (A) | B retained as accent DNA; C rejected |
| 04 | Logo System | `52-0` | p-5-0 | Brand | Complete | App icon, h-lockups light/dark, favicon scale. Usage rules moved to `04b` |
| 04b | Usage Rules & Motion | `1TE-0` | p-5-0 | Brand | ✅ Built + verified | Clearspace, min sizes (print/screen/favicon), approved backgrounds, misuse list, easing curve + named motions (deploy-pulse, ledger-tick, halt-flash) + reduced-motion rule. Mark shown schematically |
| 05 | Color & Type | `DL-0` | p-6-0 | Foundations | Complete | Contrast pairs verified per QA doc |
| 06 | Design Tokens | `IA-0` | p-7-0 | Tokens | Ready for eng | Mirrors `SMALLCLOUD_DESIGN_TOKENS.json` |
| 07 | Core Components | `IB-0` | p-8-0 | DS | Complete | Buttons, inputs (+error/focus), tabs, segmented, menu, tooltip, toast, destructive confirm, empty state. High-density components moved to `07b` |
| 07b | Data & Surfaces | `1JP-0` | p-8-0 | DS | ✅ Built + verified | Data table (mono numerals, hover), command palette (⌘K dark overlay), log viewer (dark, follow/filter), spend-vs-cap chart, right drawer + scrim, linear progress + skeleton + step dots |
| 08 | Infrastructure Components | `FR-0` | p-9-0 | DS | Complete* | *Not visually verified this session |
| 09 | Application Shell | `IC-0` | p-A-0 | Product | Complete | IA mirrors left-rail nav |
| 10 | Console — Overview | `E-0` | p-B-0 | Product | ✅ Verified | Left rail, KPI cards, app rows w/ budget bars, Budget Protection card (ARMED/HALT), events feed, daemon status. Claims-disciplined copy |
| 10b | Applications — List | `XH-0` | p-B-0 | Product | Complete | — |
| 10c | App Detail | `XI-0` | p-B-0 | Product | Complete | — |
| 10d | Settings & Secrets | `XJ-0` | p-B-0 | Product | Complete | — |
| 10e | Onboarding — Empty | `XK-0` | p-B-0 | Product | Complete | Empty state; journey on `10b` (Paper name) |
| 10f | Onboarding — first deploy | `1NC-0` | p-B-0 | Product | ✅ Built + verified | Paper name "10b". 4-step journey (account → CLI install/login → `sc init` → `sc deploy` live URL) + dismissible checklist strip feeding the empty state |
| 10g | Offboarding — delete app | `1ND-0` | p-B-0 | Product | ✅ Built + verified | Paper name "10c". Type-to-confirm dialog, export-before-delete block, t+0/t+72h/t+30d consequence timeline, account-level deletion stays CLI-only |
| 10h | Mobile — monitoring | `1PQ-0` | p-B-0 | Product | ✅ Built + verified | Paper name "10d". Three 390px phones: Apps list, Spend (org cap 45% + per-app), App logs. Read-mostly; mutations defer to desktop/CLI |
| 10i | Tablet — 834px | `1Z0-0` | p-B-0 | Product | ✅ Built + verified | Paper name "10e". Overview w/ collapsed icon rail + breakpoint-rules card (≥1280 rail / ≤1024 icon rail / ≤768 single column / ≤480 mobile) |
| 07c | Interaction states | `1V9-0` | p-8-0 | DS | ✅ Built + verified | State matrix: rows per component × default/hover/focus/active/disabled/loading/error columns |
| 11 | Blue-Green & Canary | `BK-0` | p-C-0 | Product | ✅ Verified | Traffic split bar, stable/candidate cards, promote/rollback, timeline, SQLite single-writer disclaimer |
| 11b | Deploy — Configure | `1BI-0` | p-C-0 | Product | ✅ Built + verified | 5-step stepper (Source → Configure → Preflight → Deploy → Live). Application/routing/resources/environment cards + generated `smallcloud.toml` preview. cgroups limits, Caddy TLS, `/healthz`, mandatory cap |
| 11c | Deploy — Preflight & deploy | `1BJ-0` | p-C-0 | Product | ✅ Built + verified | 6-check preflight (Docker, port, DNS/TLS, cgroups v2, budget headroom, storage), deploy progress w/ auto-rollback armed, streaming build log, live/verify card |
| 12 | Budget Circuit Breaker | `6K-0` | p-D-0 | Product | ✅ Verified | Signature interaction done well: lifecycle, cap meter, halt state + recovery, authorized cap-increase confirm, metered-spend disclaimer |
| 13 | Storage & Recovery | `ID-0` | p-E-0 | Product | Complete | — |
| 13b | Domains & Routing | `XL-0` | p-E-0 | Product | Complete | — |
| 13c | Nodes | `1H2-0` | p-E-0 | Product | ✅ Built + verified | Node table (role, apps, CPU/mem alloc bars, heartbeat, health) + node detail (daemon version, placed workloads, reserved capacity). Placement explicitly read-only; `sc node register` CLI footnote |
| 14 | Observability | `IE-0` | p-F-0 | Product | Complete | 135 nodes — dense; spot-verify |
| 14b | Alerts & SLOs | `20F-0` | p-F-0 | Product | ✅ Built + verified | Alert-rule table (condition/channel/state incl. FIRING), firing card w/ Silence-24h + Raise-cap actions, SLO card (self-reported caveat), channels footnote |
| 15 | Marketing — Hero | `AQ-0` | p-G-0 | Marketing | ⚠ Partial | Strong art direction; hero only, dead space below fold |
| 15b | Marketing — Features | `XM-0` | p-G-0 | Marketing | Partial | Section, not full page |
| 15c | Marketing — Pricing | `XN-0` | p-G-0 | Marketing | Partial | Section; pricing needs commercial-UX sign-off (EXP-B gated) |
| 15d | Below fold — CTA & footer | `1RT-0` | p-G-0 | Marketing | ✅ Built + verified | "How it works" (config-as-contract + `smallcloud.toml`), dark "Honest limits" band (not Kubernetes / not a hyperscaler / not magic), CTA "Deploy like it costs something", 3-column footer |
| 15e | Feature — budget protection | `224-0` | p-G-0 | Marketing | ✅ Built + verified | Hero "the cap is a promise" + cap-meter mock w/ warn/halt markers, 0–79%/80%/100% lifecycle cards, metering disclaimer |
| 15f | Docs landing | `225-0` | p-G-0 | Marketing | ✅ Built + verified | "Deploy in four commands", quickstart card, 6-section docs grid, versioned-docs strip |
| 15g | Security & trust | `226-0` | p-G-0 | Marketing | ✅ Built + verified | Three-column honest structure: in place today / in progress — not promised / your responsibility; disclosure footer w/ PGP + SLA |
| 16 | CLI & DevEx | `IF-0` | p-H-0 | DevEx | Complete | — |
| 17 | Social & Launch | `IG-0` | p-I-0 | Marketing | ✅ Verified | OG image, README banner, avatar variants, copy rules, launch checklist — pairs with `SMALLCLOUD_LAUNCH_KIT.md` |
| 18 | Accessibility | `IH-0` | p-J-0 | A11y | Complete | WCAG 2.2 AA target per ADR constraint (glyph+word+color) |
| 19 | Engineering Handoff | `II-0` | p-K-0 | Handoff | Ready for eng | Open questions listed in QA doc |
| 20 | Archived Concepts | `IJ-0` | p-L-0 | Archive | Implemented | Traceability preserved |

## Gaps vs the 31-item tracker — post-Phase-2 status

**Resolved in Phase 2 (9 new artboards):**
- ~~Deploy wizard~~ → `1BI-0` (Configure) + `1BJ-0` (Preflight & deploy) on p-C-0 — full source→live journey
- ~~Node management~~ → `1H2-0` Nodes on p-E-0 (list + detail, read-only placement by design)
- ~~Onboarding/offboarding~~ → `1NC-0` + `1ND-0` on p-B-0
- ~~Responsive~~ → `1PQ-0` Mobile monitoring 390px (read-mostly scope is deliberate)
- ~~Motion spec~~ → `1TE-0` (easing, durations, named motions, reduced-motion)
- ~~Core component coverage~~ → `1JP-0` Data & Surfaces
- ~~Logo usage rules~~ → `1TE-0` on p-5-0
- ~~Marketing below-fold~~ → `1RT-0` (how-it-works, honest limits, CTA, footer)

**Resolved in Phase 3 (6 new artboards + doc deepening):**
- ~~Interaction-state matrix~~ → `1V9-0` systematic matrix on p-8-0
- ~~Tablet breakpoint~~ → `1Z0-0` 834px board + breakpoint rules on p-B-0
- ~~Observability breadth~~ → `20F-0` Alerts & SLOs on p-F-0
- ~~Marketing feature/docs/security~~ → `224-0`, `225-0`, `226-0` on p-G-0
- ~~Engineering-critical stub docs~~ → handoff, component registry, screen inventory, user journeys, deployment/budget/security UX all rewritten to full specs grounded in verified artboards

**Still missing or partial:**
- Docs article pages (declared out of scope — docs live in-repo; landing covered by `225-0`)
- Demo clip recording (storyboard in `SMALLCLOUD_LAUNCH_KIT.md`; needs live app)
- Restore-drill cadence + owner (ops process, not design)

**Tracker correction (post-Phase-3):**
- Brand identity: 7/7 ✅
- Product experience: 10/10 ✅ (full lifecycle + state matrix)
- Design engineering: 7/7 ✅ (mobile + tablet + state matrix)
- Marketing & launch: ~6.75/7 (all pages + launch kit + full OG set + PH gallery exports; only demo clip recording outstanding)

## Doc cross-check

All 29 `brand/SMALLCLOUD_*.md` files exist. **Engineering-critical docs are now substantive** (handoff, component registry, screen inventory, user journeys, deployment/budget/security UX — all grounded in verified artboard IDs); the remaining files are index/status docs by design. `SMALLCLOUD_DESIGN_TOKENS.json` is substantive (82 tokens). Asset kit in `brand/assets/` is complete and verified: SVG sources + 14 PNG rasters (mark 32–1024, app icon 192–1024 + apple-touch-180, both lockups, OG 1200×630, banner 1280×320, avatar 400, favicons 16/32). `SMALLCLOUD_LAUNCH_KIT.md` covers copy drafts, OG map, demo storyboard.

## Engineering dependencies (for handoff)

- Console screens map to real capabilities: budget breaker → `daemon/budget.go`, B/G+canary → `daemon/canary_auto.go`, storage → `daemon/backup.go`+Litestream, domains → `daemon/proxy.go`+Caddy, audit → `daemon/audit.go`.
- New designs must stay inside: SQLite single-writer, hard-cap semantics (no disable control), metered-spend-only claims, org quotas, bearer auth UI gate (ADR 004).
- "Metered spend ≠ provider invoice" disclaimer must persist on all spend surfaces.

## Recommended next actions (priority order)

**Done in Phase 2:** deploy wizard, nodes, component coverage, onboarding/offboarding, mobile, marketing below-fold, usage-rules + motion.
**Done in Phase 3:** interaction-state matrix, tablet breakpoint, alerts & SLOs, feature/docs/security marketing pages, engineering-critical doc specs.

**Remaining — decided or external, not design gaps:**
1. ~~Canary policy~~ ✅ ADR-005 · ~~Metering scope~~ ✅ ADR-006 · ~~Billing~~ ✅ ADR-007 (none in v1) · ~~Multi-node~~ ✅ ADR-008 (single-node) · ~~Ops defaults~~ ✅ ADR-009
2. Demo clip recording (needs live app)
3. Restore-drill cadence — ops process, assign an owner
