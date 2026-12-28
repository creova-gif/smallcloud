# DESIGN_SYSTEM_AUDIT — smallcloud

Audit date: 2026-12-28. Sources of truth: Paper workspace
`01M8HPGJS1WXFXV2BH9X1C4AHA` (21 pages), `brand/` (30+ spec docs,
`SMALLCLOUD_DESIGN_TOKENS.json` = 82 tokens, `assets/svg|png|favicon`),
`cp/site/` + `cp/console/index.html` implementations.

## Brand kit preflight (§4.1 checklist)

| Element | Status | Evidence |
|---|---|---|
| Logo + variations | ✅ | `brand/assets/svg/logo-mark.svg`, lockups (light/dark), app icon, avatar, GitHub banner, OG image; ADR-003 records the identity decision |
| Clear space / min sizes | ✅ | `brand/SMALLCLOUD_LOGO_SYSTEM.md` |
| Colour palette + semantics | ✅ | "The Cap" system — cloud/sage/mist/ink/pine/mint/evergreen; `SMALLCLOUD_COLOR_SYSTEM.md` + tokens JSON |
| Typography | ✅ | Space Grotesk display / Inter UI / JetBrains Mono / Instrument Serif editorial; loaded in `cp/site` and console |
| Spacing system | ✅ | 4px scale in tokens; site + console follow it |
| Iconography | ✅ | consistent line-icon treatment in console (no emoji icons found) |
| Dark/light themes | ✅ | console botanical dark system + light site hero variants |
| Accessibility | ✅ | `brand/SMALLCLOUD_ACCESSIBILITY.md`, `SMALLCLOUD_DESIGN_QA.md`; auth-gated UI has aria labels (`daemon/ui.go`) |
| Brand voice/messaging | ✅ | `SMALLCLOUD_POSITIONING.md`, `SMALLCLOUD_BRAND_STRATEGY.md`, `SMALLCLOUD_MARKETING_WEBSITE.md` |
| Marketing/social templates | ⚠️ partial | OG image asset exists; site pages lack per-page og:/twitter: meta (G1) |

## Implementation fidelity

- **Console** (`cp/console/index.html`): rebuilt to Paper console artboard
  (p-B-0) per `docs/commercial/RELEASE_READINESS.md` §2 — rail nav, stat
  cards, budget panel, audit feed, app-detail tabs (Overview/Releases/
  Domains/Storage/Settings), deploy wizard, observability page, onboarding
  empty state + first-deploy checklist, type-to-confirm delete. Responsive
  breakpoints at 1100/860/640px. Every control calls a real CP route —
  verified against `cp/server.go` mux table.
- **Marketing site** (`cp/site/`): 6 pages (index/features/budget/docs/
  pricing/security) matching Paper marketing artboards; embedded in the CP
  binary, `{{version}}` badge injected at serve time.
- **Daemon UI** (`daemon/ui.go`): lightweight operator dashboard, auth-gated.

## Gaps found

1. **G1 — SEO/social metadata absent** on all site pages: no `og:*`,
   `twitter:*`, `canonical`, JSON-LD, `sitemap.xml`, or `robots.txt`.
   Blocks link-preview rendering and crawlability. Fix in progress.
2. **G2 — No `PRODUCT.md`** at repo root for design tooling (impeccable
   reports `NO_PRODUCT_MD`). `brand/` docs cover it but aren't in the
   conventional location agents look.
3. Minor: email alert digest channel not implemented (console copy is
   honest about it — see PRODUCT_AUDIT).

## Verdict

The brand kit is unusually complete for this stage — tokens, assets,
screen specs, and QA docs all exist and the shipped UI matches Paper
artboards. No defective or second design language found in code. The kit
needs no repair; only the site's metadata surface lags the kit.
