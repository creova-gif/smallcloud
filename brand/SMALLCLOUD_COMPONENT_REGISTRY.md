# SmallCloud — Component Registry

**Classification:** Ready for engineering
**Paper reference:** `07 / Core Components` (p-8-0), `08 / Infrastructure Components` (p-9-0)

## Core
| Component | States | Notes |
|---|---|---|
| Button | primary (evergreen fill), secondary (outline), ghost, danger-outline, disabled; sm/md | Fill only for the single primary action |
| Input | default, focus (2px evergreen ring), error (red-deep border + msg), suffix units | Mono for IDs/values |
| Tabs | underline style, active evergreen | Keyboard-arrow navigable |
| Segmented | pill group in cloud bg | Time ranges, view switchers |
| Menu | item + kbd shortcut, hover cloud bg | Destructive items separated + muted |
| Tooltip | forest bg, ≤2 lines | Context only, never required info |
| Toast | white, left status border, action slot | Alert-adjacent; links to affected object |
| Dialog/Confirm | cloud panel, type-to-confirm for destructive | Focus-trapped, Esc closes non-destructive |
| Empty state | mark tile + headline + one action | Teaches the command, doesn't just say "none" |

## Infrastructure
| Component | States | Notes |
|---|---|---|
| Status badge | healthy ● / deploying ◐ / canary ◐% / warning ▲ / failed ✕ / halted ■ / offline ○ | glyph+word+tint, mono 10px |
| Budget bar | ok mint / warn amber+tick / halted red | % + word label, warn marker at 80% |
| Canary slider | 0–100%, production-confirm | drag sets traffic split |
| Node card | cpu/mem bars + status badge + meta | heartbeat age mono |
| Backup status | verified / lag warn | verified ≠ restored |
| Log viewer | forest panel, level colors, mono | level glyph + colored level word |
| Secret input | masked, reveal is audit-logged | never plaintext-by-default |
| Alert card | severity border + what/where/action | every alert resolves to an action |
