# SmallCloud — Component Registry

**Classification:** Ready for engineering
**Paper reference:** `07 / Core Components` (p-8-0), `07b / Data & Surfaces` (`1JP-0`), `07c / Interaction States` (`1V9-0`), `08 / Infrastructure Components` (p-9-0)

Every component ships with a defined state matrix. States are columns: **default · hover · focus · active · disabled · loading · error** — see `07c` for the full grid. Rules that apply everywhere:

- Focus is always a 2px evergreen ring, never color-only.
- Disabled means unavailable, never hidden — paired with a reason where space allows.
- Loading keeps layout stable (skeleton in the component's own footprint, not a spinner that shifts siblings).
- Error states name the cause and the next action; no bare red.

## Core

| Component | States | Notes |
|---|---|---|
| Button | primary (evergreen fill), secondary (outline), ghost, danger-outline, disabled, loading; sm/md | Fill only for the single primary action on a surface. Loading shows label + spinner, keeps width. |
| Input | default, focus (2px evergreen ring), error (red-deep border + message), suffix units, disabled | Mono for IDs/values. Error message sits inline below, never toast-only. |
| Select | default, open, disabled | Same chrome as Input. |
| Tabs | underline style, active evergreen | Keyboard-arrow navigable; badge counts allowed. |
| Segmented | pill group in cloud bg | Time ranges, view switchers. ≤4 segments. |
| Menu | item + kbd shortcut, hover cloud bg | Destructive items separated by divider + muted label. |
| Tooltip | forest bg, ≤2 lines | Context only — never required info or warnings. |
| Toast | white, left status border, action slot | Alert-adjacent; links to the affected object. Auto-dismiss except warn/halt severity. |
| Dialog/Confirm | cloud panel, type-to-confirm for destructive | Focus-trapped, Esc closes non-destructive. Destructive requires typing the object name or amount. |
| Empty state | mark tile + headline + one action | Teaches the command ("$ sc deploy"), doesn't just say "none". |

## Data & surfaces (`07b`)

| Component | States | Notes |
|---|---|---|
| Data table | header mono 10px caps, row hover, empty, loading skeleton | Status column is always badge component, never bare color. |
| ⌘K command palette | open, filtered-empty | All keyboard; destructive commands show confirm suffix. |
| Log viewer | forest panel, level colors, mono 11px | Level = glyph + colored word. Timestamps mono. Streaming indicator distinct from paused. |
| Spend-vs-cap chart | area fill evergreen, warn line amber, cap line red | Y-axis in $. Warn at 80%, cap at 100% — same marks as Budget bar. |
| Drawer | right-side, 400px, scrim | Detail/inspect only; mutations stay in-page or in dialogs. |
| Progress | determinate bar, indeterminate strip, step dots | Steps labeled; failed step shows ✕ + reason inline. |

## Infrastructure (`08`)

| Component | States | Notes |
|---|---|---|
| Status badge | healthy ● / deploying ◐ / canary ◐% / warning ▲ / failed ✕ / halted ■ / offline ○ | glyph + word + tint/deep color pair, mono 10px uppercase. The convention is glyph+word+color — never color alone. |
| Budget bar | ok mint / warn amber+tick / halted red | % + word label, warn marker at 80%. Amounts labeled "metered". |
| Canary slider | 0–100%, production-confirm | Drag sets traffic split; committing a split change confirms. |
| Node card | cpu/mem bars + status badge + meta | Heartbeat age in mono; offline node keeps last-known values dimmed. |
| Backup status | verified / lag warn | "Verified" means snapshot exists — never implies a tested restore. |
| Secret input | masked, reveal is audit-logged | Never plaintext-by-default; reveal button labeled "reveal", not an eye icon alone. |
| Alert card | severity border + what/where/action | Every alert resolves to an action button — no dead-end notifications. |
| Preflight check row | pass ● / fail ✕ + fix hint | Failures link to the fix, not just the symptom. |

## Microcopy contract

- Status words are fixed: `live · deploying · canary · warning · failed · halted · offline`. No synonyms.
- CLI commands render in JetBrains Mono with a leading `$`.
- Money is always `$x.xx / $cap` and carries "metered" on first mention per surface.
- Timestamps are relative ≤24h ("2h ago"), absolute UTC beyond.
