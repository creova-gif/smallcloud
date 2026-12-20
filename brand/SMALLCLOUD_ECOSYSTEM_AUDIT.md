# SmallCloud — Ecosystem Audit & Expansion Plan (Phase 4)

**Audit date:** 2026-07-13
**Method:** Repository-first audit — `README.md`, `docs/THREAT_MODEL.md`, `docs/adr/001–013`, `docs/designs/hosted-control-plane.md`, `docs/openapi.yaml`, `cp/`, `agent/`, `daemon/` package layout, `templates/` — cross-referenced with live Paper MCP inspection of file `01M8HPGJS1WXFXV2BH9X1C4AHA`.
**Precedes:** `SMALLCLOUD_PAPER_AUDIT.md` (Phases 1–3, 39 artboards verified).

## 1. Capability classification

Verified against code and docs. **Implemented** = shipped in the binary and exercised by tests/benchmarks. **Partial** = exists but constrained or behind flags. **Planned** = documented design, no shipped surface. **Experimental** = explicitly gated/experimental in code.

| Capability | Status | Evidence |
|---|---|---|
| Repo → HTTPS deploy (`deploy`, `init`, `templates`, `package`, runtime auto-detect) | Implemented | `cli/cli.go`, `templates/{fastapi,node,go}-sqlite`, benchmarks in README |
| Blue/Green + canary (`canary`, `promote`, `rollback`, `canary-reconcile`) | Implemented | `daemon/canary_auto.go`, `daemon/proxy.go`, ADR-005 |
| Budget circuit breaker (`budget`, `meter`, `rollover`, `org-quota`) | Implemented | `daemon/budget.go`, ADR-006; `hard_stop` cannot be disabled; cap ≤ $10,000 |
| cgroups v2 resource limits | Implemented | `daemon/cgroup.go`, `DockerRuntime` `--cpus/--memory/--pids-limit` |
| SQLite + Litestream replication, snapshot prune/verify | Implemented | `daemon/storage`, `verify-snapshot`, `prune` |
| Backup / restore bundle + restore drill (RPO receipt) | Implemented | `backup`, `restore-bundle`, `drill` CLI |
| GitOps (repo bind, push→deploy, PR→preview) | Implemented | `bind`, `daemon/gitops.go`, HMAC webhook verify |
| Preview environments (TTL-bound, ≤4/app, drain) | Implemented | `deploy --preview`, `daemon/preview.go` |
| Alerts + signed webhook channels | Implemented | `alerts`, `alert-channel`, `daemon/webhook.go` |
| Env var management (sealed at rest, audited reveal) | Implemented | `env`, `daemon/seal.go`, `SMALLCLOUD_STATE_KEY` |
| Scoped API tokens (`sc_*`, digest-only storage) | Implemented | `token`, `daemon/tokens.go` |
| Private apps + share links (`sc_share_*` → `sc_key` cookie) | Implemented | `/v1/gate`, forward-auth via Caddy |
| Local operator Web UI + `/metrics` | Implemented | `daemon` embedded UI, ADR-004 auth gate |
| Cloud link — BYO daemon via long-poll tunnel | Implemented | `cloud link/unlink/status`, `daemon/cloudlink.go`, `cp/` |
| MCP agent surface (~20 tools, stdio + `POST /mcp`) | Implemented | `agent/server.go`, `manifest` registry |
| Nodes / worker pool (`nodes`, edge routing status) | Partial | Registration + status ship; **placement is read-only**; ADR-008 keeps single-node truth for the daemon itself |
| Hosted control plane (`smallcloud-cp`, accounts/orgs/console) | Partial | `cp/` binary ships with `/console`; **hosted compute gated** by `SMALLCLOUD_HOSTED_COMPUTE=true` + THREAT_MODEL §4; managed replica buckets 404 unless `SMALLCLOUD_S3_*` configured |
| Stripe-gated deployments on CP | Experimental | `cp/billing.go`, `cp/checkout.go` exist; ADR-007 = **no billing in v1** for the daemon; CP billing requires live Stripe envs — treat as pre-commercial |
| Desktop application | Proposed | No code. Design as concept surface only |
| Mobile companion app | Proposed | No code. 390px monitoring boards exist (read-mostly); no mutations on mobile |
| Billing / invoices UI | Planned | Blocked on ADR-007 reversal; design must show metered spend only, labeled "estimate — not an invoice" |
| Point-in-time recovery | Not supported | Litestream restores to replica/snapshot; no PITR. Do not design PITR as production |
| Multi-region / edge fleet | Not supported | Single-node per ADR-008; `nodes` = registration/status only |

## 2. Hosted-compute readiness verdict

`SMALLCLOUD_HOSTED_COMPUTE=true` lifts the THREAT_MODEL §4.2 gate; relayed tasks carry per-daemon `sc_cp_*` secrets resolved to scoped (non-admin) tokens. **Design rule:** any screen implying commercially available managed compute must be labeled experimental until the gate is lifted in a shipping deployment, and must never promise isolation properties of rootless Docker/microVMs (THREAT_MODEL §4.2 calls out the host Docker socket as root-equivalent).

## 3. Paper coverage map — existing 39 artboards

All pages 00–20 verified in the prior audit; this expansion adds pages for the six signature experiences plus the creative/community program. Zero Paper components on file — new work continues as native layers; reusable patterns are candidates for later extraction.

**Gaps this phase closes:**

| Master-prompt area | Prior coverage | Action |
|---|---|---|
| Visual Infrastructure Canvas | None | New page — topology built only from real data (app/release/node/route/db/replica/breaker) |
| Budget Control Centre | `12 — Budget Management` (circuit-breaker lifecycle) | Extend with dedicated centre: org quota, per-app caps, audit trail, halt/resume, rollover |
| Deployment Studio | `11` (wizard + B/G) | Extend with Release Operations Centre (history + traffic + health + budget + actions) |
| Agent Deployment Console | `manifest` referenced only | New page — tool registry, receipts, scoped permissions, approval |
| Recovery Centre | `13` (storage & recovery) | Extend with drill receipts, replica freshness, retention, failure states |
| Desktop app | None | New page — proposed surface, labeled concept |
| Hosted CP console | Not designed | New page — `smallcloud-cp /console`, linked vs hosted compute |
| Preview environments | `deploy --preview` only via CLI docs | New page — card, expiry, cap-shared spend |
| API/SDK/MCP, security | Partial in `19 — Engineering Handoff` | New pages — manifest-driven tool surface, token/share/permission states |
| Pattern/material/motion/character/editorial/stickers/wallpapers/merch/events | `17 — Social & Launch` only | New lab pages, seeded with direction boards |

## 4. Expanded page architecture

Existing page **IDs are preserved**; names renumbered to the master-prompt scheme. New pages seeded in dependency order.

| # | Page | Source |
|---:|---|---|
| 00 | Master Index | ← 00 Project Cover (cover artboard retained) |
| 01 | Brand Strategy | ← 01 Product Strategy |
| 02 | Competitive Landscape | ← 02 |
| 03 | Visual Identity | ← 03 Creative Directions |
| 04 | Logo and The Cap | ← 04 Logo System |
| 05 | Design Foundations | ← 05 Color & Typography |
| 06 | Design Tokens and Themes | ← 06 Design Tokens |
| 07 | Core Components | ← 07 |
| 08 | Infrastructure Components | ← 08 |
| 09 | Information Architecture | ← 09 Application Shell |
| 10 | User Journeys | NEW — maps `SMALLCLOUD_USER_JOURNEYS.md` |
| 11 | Desktop Application | NEW — proposed surface |
| 12 | Web Console | ← 10 Console (High-Fidelity) |
| 13 | Mobile and Tablet | NEW — pulls 390px/834px boards into dedicated page |
| 14 | Visual Infrastructure Canvas | NEW — P0 |
| 15 | Deployment and Releases | ← 11 Deployment & Releases + Release Ops board |
| 16 | Budget and Cost Control | ← 12 Budget Management + Control Centre board |
| 17 | Storage and Recovery | ← 13 + Recovery Centre board |
| 18 | Observability | ← 14 |
| 19 | Nodes and Compute | NEW — node pool, worker status, placement |
| 20 | Cloud Linking and Hosted Control | NEW — tunnel, CP console, hosted-compute gate |
| 21 | Preview Environments | NEW — preview lifecycle |
| 22 | Agent-Native Infrastructure | NEW — P1 |
| 23 | CLI and Terminal | ← 16 Developer Experience & CLI |
| 24 | API, SDK and MCP | NEW — manifest-driven |
| 25 | Security and Permissions | NEW — tokens, shares, auth gate |
| 26 | Developer Documentation | NEW — docs IA (landing exists in `15f`) |
| 27 | Website | ← 15 Marketing Website |
| 28 | Social Media Studio | ← 17 Social & Launch |
| 29 | Pattern Laboratory | NEW |
| 30 | Material Laboratory | NEW |
| 31 | Texture Laboratory | NEW |
| 32 | Light and Form Laboratory | NEW |
| 33 | Infrastructure Visualization Lab | NEW |
| 34 | Motion Design System | NEW — extends `04b` motion rules |
| 35 | Creative Motion and Films | NEW |
| 36 | Character and Objects | NEW — exploratory |
| 37 | Editorial and Research | NEW |
| 38 | Stickers and Collectibles | NEW |
| 39 | Wallpapers and Screensavers | NEW |
| 40 | Merchandise and Packaging | NEW |
| 41 | Events and Workshops | NEW |
| 42 | Experimental Laboratory | NEW — EdgeGate, hosted compute, cost simulator concepts |
| 43 | Reusable Components and Assets | NEW — asset index masters |
| 44 | Accessibility | ← 18 |
| 45 | Engineering Handoff | ← 19 |
| 46 | Export-Ready Assets | NEW — export manifest |
| 47 | Archive | ← 20 Archived Concepts |

Dividers: after 08 (foundations → product), after 26 (product → marketing/labs), after 28 (marketing → creative labs), after 41 (labs → governance), governance block 42–47.

## 5. Design rules carried into every new surface

1. **Metered spend ≠ provider invoice** — disclaimer on every spend surface.
2. **Hard cap is unconditional** — no "disable cap" control anywhere; `hard_stop` cannot be turned off.
3. **Verified backup ≠ tested recovery** — drill receipts are separate artifacts from backup rows.
4. **Placement is read-only** (ADR-008); nodes show status, not drag-to-place.
5. **Hosted compute labeled experimental** until `SMALLCLOUD_HOSTED_COMPUTE` ships enabled.
6. **No zero-downtime or guaranteed-deploy-time claims.**
7. **Glyph + word + color** on every status (WCAG 2.2 AA per ADR-003 constraint).
8. **Proposed surfaces carry a "Concept" chip** — desktop, mobile mutations, billing.
9. **Synthetic data labeled** — all sample spend/logs marked as demonstration data.
10. **SQLite single-writer** — topology/canvas never shows multi-writer replicas.

## 6. Build log

Workspace restructured to the 47-page architecture above (4 divider pages: Pa1D after 08, Pa1E after 26, Pa1F after 28, Pa1G after 41). All original page IDs preserved.

| Page | Artboard | Status |
|---|---|---|
| 14 Visual Infrastructure Canvas | `14 / Canvas — Org Topology` (`a270`) | **Built + verified** — node card, spine, 3 app rows, edge fans, resource grids, legend |
| 15 Deployment and Releases | `15b / Release Operations Centre` (`a2K8`) | **Built + verified** — 80/20 split controller, release history, canary eval, deploy receipt, budget strip |
| 16 Budget and Cost Control | `16b / Budget Control Centre` (`a2EN`) | **Built + verified** — org quota, 7-stage cap lifecycle, budget lanes, halt detail, audit trail, spend chart |
| 17 Storage and Recovery | `17b / Recovery and Backup Centre` (`a2RH`) | **Built + verified** — restore-point timeline, replica table, drill receipt + history, retention |
| 22 Agent-Native Infrastructure | `22 / Agent Deployment Console` (`a2O4`) | **Built + verified** — live session w/ 403+402 denials, 20-tool catalog, scoped tokens, agent policy |
| 11 Desktop Application | `11 / SmallCloud Desktop — Concept` (`a2WN`) | **Built + verified** — window mock, menubar popover, notification; `PROPOSED` chip |
| 10, 13, 19–21, 24–26 | Cover boards (`a303`–`a30A`) | **Seeded** — cover + status chips (13 PROPOSED, 20 GATED) |
| 29–36, 42 | Cover boards (`a30B`–`a30I`, `a30O`) | **Seeded** — EXPERIMENTAL chips; 42 marked NOT SHIPPED — EVER |
| 37–41 | Cover boards (`a30J`–`a30N`) | **Seeded** — light cloud grounds, BRAND chips |
| 43, 46 | Cover boards (`a30P`, `a30Q`) | **Seeded** — SYSTEM chips |
| 20 Cloud Linking | `20b / Cloud Linking — Control Plane` (`a36R`) | **Built + verified** — relay tunnel diagram, linked daemons, relayed tasks, pairing strip, hosted-compute gate card, billing status |
