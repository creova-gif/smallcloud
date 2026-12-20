# SmallCloud — Paper Workspace Plan

**Classification:** Implemented
**File:** https://app.paper.design/file/01M8HPGJS1WXFXV2BH9X1C4AHA
**Last restructure:** expanded from 21 → 47 pages, 5 sections with divider pages

## Structure — 47 pages

### Foundation (00–08)
| # | Page | Key artboards |
|---|---|---|
| 00 | Master Index | cover |
| 01 | Brand Strategy | — |
| 02 | Competitive | — |
| 03 | Visual Identity | — |
| 04 | Logo and The Cap | — |
| 05 | Design Foundations | — |
| 06 | Design Tokens and Themes | — |
| 07 | Core Components | — |
| 08 | Infrastructure Components | — |
| — | *(divider: Product)* | — |

### Product (09–26)
| # | Page | Key artboards |
|---|---|---|
| 09 | Information Architecture | — |
| 10 | User Journeys | `10 / User Journeys — Cover` |
| 11 | Desktop Application | `11 / SmallCloud Desktop — Concept` (PROPOSED) |
| 12 | Web Console | — |
| 13 | Mobile and Tablet | `13 / Mobile and Tablet — Cover` (PROPOSED) |
| 14 | Visual Infrastructure Canvas | `14 / Canvas — Org Topology` |
| 15 | Deployment and Releases | `15b / Release Operations Centre` |
| 16 | Budget and Cost Control | `16b / Budget Control Centre` |
| 17 | Storage and Recovery | `17b / Recovery and Backup Centre` |
| 18 | Observability | — |
| 19 | Nodes and Compute | `19 / Nodes and Compute — Cover` |
| 20 | Cloud Linking and Hosted Control | `20 / Cloud Linking — Cover`, `20b / Cloud Linking — Control Plane` (GATED) |
| 21 | Preview Environments | `21 / Preview Environments — Cover` |
| 22 | Agent-Native Infrastructure | `22 / Agent Deployment Console` |
| 23 | CLI and Terminal | — |
| 24 | API, SDK and MCP | `24 / API, SDK and MCP — Cover` |
| 25 | Security and Permissions | `25 / Security and Permissions — Cover` |
| 26 | Developer Documentation | `26 / Developer Documentation — Cover` |
| — | *(divider: Surface)* | — |

### Surface (27–28)
| # | Page | Key artboards |
|---|---|---|
| 27 | Website | — |
| 28 | Social Media Studio | — |
| — | *(divider: Labs & Brand)* | — |

### Labs & Brand (29–41)
| # | Page | Key artboards |
|---|---|---|
| 29 | Pattern Lab | `29 / Pattern Lab — Cover` |
| 30 | Material Lab | `30 / Material Lab — Cover` |
| 31 | Texture Lab | `31 / Texture Lab — Cover` |
| 32 | Light and Form | `32 / Light and Form — Cover` |
| 33 | Infra Visualization Lab | `33 / Infra Visualization Lab — Cover` |
| 34 | Motion Design System | `34 / Motion Design System — Cover` |
| 35 | Creative Motion and Films | `35 / Creative Motion and Films — Cover` |
| 36 | Character and Objects | `36 / Character and Objects — Cover` |
| 37 | Editorial | `37 / Editorial — Cover` |
| 38 | Stickers | `38 / Stickers — Cover` |
| 39 | Wallpapers | `39 / Wallpapers — Cover` |
| 40 | Merchandise | `40 / Merchandise — Cover` |
| 41 | Events | `41 / Events — Cover` |
| — | *(divider: System)* | — |

### System (42–47)
| # | Page | Key artboards |
|---|---|---|
| 42 | Experimental Laboratory | `42 / Experimental Laboratory — Cover` (NOT SHIPPED — EVER) |
| 43 | Reusable Components | `43 / Reusable Components — Cover` |
| 44 | Accessibility | — |
| 45 | Engineering Handoff | — |
| 46 | Export-Ready Assets | `46 / Export-Ready Assets — Cover` |
| 47 | Archive | — |

## Signature experiences (built, screenshot-verified)
- `14 / Canvas — Org Topology` (page 14, `a270`) — org "acme" topology: node card, spine, 3 app rows with edge fans + resource grids, health/spend/events tabs.
- `15b / Release Operations Centre` (page 15, `a2K8`) — traffic split controller (80/20 canary), release history, canary eval, deploy receipt, budget strip.
- `16b / Budget Control Centre` (page 16, `a2EN`) — org quota, 7-stage cap lifecycle, app budget lanes, halt resolution, audit trail, spend-by-day.
- `17b / Recovery and Backup Centre` (page 17, `a2RH`) — restore-point timeline, replica table, drill receipt, drill history, retention.
- `22 / Agent Deployment Console` (page 22, `a2O4`) — live agent session (MCP tool calls incl. 403/402 denials), 20-tool catalog, scoped tokens, agent policy.
- `11 / SmallCloud Desktop — Concept` (page 11, `a2WN`) — native window mock, menubar popover, notification. Marked PROPOSED.

## Conventions
- All elements native editable (no flattened images), layer names semantic.
- 82 tokens on the file, Tailwind namespaces; artboards consume semantic aliases.
- Ops surfaces on `forest` ink, hairline `mist` strokes, mono numerals — instrumentation, not decoration.
- Artboards 1440px desktop; spec pages white or cloud; cover boards 1440×420.
- Status chips required on non-shipped surfaces: `PROPOSED`, `GATED`, `EXPERIMENTAL`, `NOT SHIPPED — EVER`.
- "Metered spend ≠ provider invoice" disclaimer persists on all spend surfaces.
- `azure`/`amber`/`red` reserved strictly for operational states; `mint` is the only brand accent on dark surfaces.
- Archive page keeps rejected/superseded work for traceability.

## Page ID map (for MCP calls, `fileId: 01M8HPGJS1WXFXV2BH9X1C4AHA`)
Existing pages keep original IDs under new numbers: p-1-0→00, p-2-0→01, p-3-0→02, p-4-0→03, p-5-0→04, p-6-0→05, p-7-0→06, p-8-0→07, p-9-0→08, p-A-0→09, p-B-0→12, p-C-0→15, p-D-0→16, p-E-0→17, p-F-0→18, p-G-0→27, p-H-0→23, p-I-0→28, p-J-0→44, p-K-0→45, p-L-0→47.
New pages: PaM→10, PaN→11, PaO→13, PaP→14, PaQ→19, PaR→20, PaS→21, PaT→22, PaU→24, PaV→25, PaW→26, PaX→29, PaY→30, PaZ→31, Pa10→32, Pa11→33, Pa12→34, Pa13→35, Pa14→36, Pa15→37, Pa16→38, Pa17→39, Pa18→40, Pa19→41, Pa1A→42, Pa1B→43, Pa1C→46; dividers Pa1D, Pa1E, Pa1F, Pa1G.
