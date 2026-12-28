# SmallCloud — Color System

**Classification:** Approved design
**Paper reference:** `05 / Color & Type` (p-6-0), `06 / Design Tokens` (p-7-0)

## Raw palette
| Token | Hex | Role |
|---|---|---|
| white | #FFFFFF | surface |
| cloud | #EEF4EA | canvas |
| mist | #D7E2D3 | borders |
| sage | #81978C | muted text on dark surfaces, offline, decorative |
| sage-ink | #576B5D | muted text on light surfaces (AA-safe) |
| ink | #1A2420 | primary text |
| ink-secondary | #5A6B60 | secondary text |
| forest | #12251F | dark canvas |
| pine | #1B332A | dark surface |
| mint | #B7F3AC | signature accent |
| mint-deep | #3E7C4F | healthy / text-safe accent |
| evergreen | #26543B | primary action |
| azure / azure-deep | #8AD8F0 / #11698A | deploying, canary |
| amber / amber-deep | #FFB454 / #8A5410 | warning |
| red / red-deep | #FF6B6B / #B3261E | failed, halted |

## Semantic layer
`bg-canvas/surface/dark` · `text-primary/secondary/muted/on-dark` · `accent`, `accent-deep`, `action`, `border` · status: `healthy/deploying/warning/failed/offline`.
Components consume semantic tokens only — palette shifts propagate without touching components.

## Status pairing rule
Every status uses **tint background + deep text/icon**: healthy #E4F2DC+#3E7C4F · deploying #E0F2F8+#11698A · warning #FFF3E0+#8A5410 · failed/halted #FBEAEA+#B3261E · offline cloud+sage. Status is never carried by color alone (see SMALLCLOUD_ACCESSIBILITY.md).

## Usage ratios
~70% neutral (cloud/white/ink) · ~20% dark (ops surfaces, hero) · ~10% accent/status. Mint is a highlight — if a screen is >15% mint, it reads as decoration, not signal.
