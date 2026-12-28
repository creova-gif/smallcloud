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

## Gaps found (all resolved)

1. **G1 — SEO/social metadata absent** on all site pages — **fixed**
   (canonical, OG/Twitter, JSON-LD, `/sitemap.xml`, `/robots.txt`; PR #72).
2. **G2 — No `PRODUCT.md`** at repo root — **fixed** (PR #72).
3. **G3 — Email alert channel** — **fixed** (`kind=email` + SMTP relay;
   PR #74).
4. **A11y contrast defect in the kit itself** — `sage` (#81978C) was
   mapped to `text-muted` but measures ~2.9:1 on light surfaces (fails
   WCAG AA for small text). **Fixed at the source**: new `sage-ink`
   (#576B5D, 5.1:1 on cloud / 5.7:1 on white) raw token +
   `text-muted-strong` semantic in `SMALLCLOUD_DESIGN_TOKENS.json`,
   documented in `SMALLCLOUD_COLOR_SYSTEM.md` and
   `SMALLCLOUD_ACCESSIBILITY.md`; applied to all small-text-on-light
   usages in `cp/site` and `cp/console`. `sage` remains correct for
   on-dark surfaces and decorative use.
5. **Console a11y pass** — form controls gained `aria-label`s (23
   inputs/selects/textareas), app rows + deploy rows are keyboard
   operable (`role=button`, Enter/Space), command palette has
   dialog/listbox/combobox semantics, modals are `role=dialog
   aria-modal`, app-detail tabs are a `tablist`, global
   `:focus-visible` ring added, login accepts Enter. Site footer column
   headings changed from skipped-level `<h5>` to `<p class="fcol-h">`.

## Verdict

The brand kit is unusually complete for this stage — tokens, assets,
screen specs, and QA docs all exist and the shipped UI matches Paper
artboards. One kit-level defect was found and repaired (sage text-muted
contrast → `sage-ink` token); no second design language exists in code.
