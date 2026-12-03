# SmallCloud — Design System

**Classification:** Approved design
**Paper reference:** pages 06–09 of `01M8HPGJS1WXFXV2BH9X1C4AHA`

## Layers
1. **Tokens** (82) — raw → semantic. Source of truth: SMALLCLOUD_DESIGN_TOKENS.json.
2. **Primitives** — buttons, inputs, badges, tabs, cards, dialogs, toasts, tooltips.
3. **Infrastructure patterns** — status badges, budget bars, canary slider, node cards, log viewer, secret inputs.
4. **Compositions** — shell (rail + topbar + content), page templates.

## Component rules
- Status badges: icon glyph + word + tint/deep pair, always.
- Destructive actions: red-deep border (not filled) until confirmation step; final confirm is type-to-confirm.
- Focus: 2px evergreen ring on every interactive element.
- Density: 13px base, 4px spacing scale, radius 6–14px.
- Dark surfaces (observability, logs, terminal): forest bg, pine cards, mint/azure/amber/red semantic colors.

## Non-negotiables
- Budget state reachable in ≤2 clicks from any view.
- Numbers align (mono) everywhere they compare.
- No status conveyed by color alone.
