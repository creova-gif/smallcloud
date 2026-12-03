# SmallCloud — Information Architecture

**Classification:** Approved design
**Paper reference:** `09 / Application Shell` (p-A-0)

## Shell
240px rail (forest) + topbar (⌘K search, org budget badge, account) + content region (max-width 1180, padding 24–32) + optional contextual rail.

## Navigation (flat, no nesting)
| Item | Shortcut | Badge |
|---|---|---|
| Overview | ⌘1 | — |
| Applications | ⌘2 | count |
| Deployments | ⌘3 | in-flight count |
| Budget | ⌘4 | warning count (amber) |
| Infrastructure | ⌘5 | degraded count |
| Storage | ⌘6 | — |
| Logs | ⌘7 | — |
| Settings | ⌘, | — |

## Rules
- Budget is a first-level item, never buried under Settings.
- Warning counts appear on nav items, amber only for action-needed.
- Breadcrumbs under topbar for app-scoped pages: Applications / :app / :section.
- ⌘K is a fast path, not the only path — every action exists in menus.
- Every view reaches budget state in ≤2 clicks.
