# PRODUCT_COMPLETION_TRACKER

Master tracker for the autonomous product-completion directive. Statuses:
Not started · Investigating · In progress · Implemented · Testing · PR open ·
Changes requested · Approved · Merged · Deployed · Verified · Blocked (external).

Last updated: 2026-12-28 · `main` @ `9667eb5`

## Phase 1 — Discovery & assessment

| Item | Status | Evidence |
|---|---|---|
| Repo/stack/branch/docs discovery | Verified | `PRODUCT_AUDIT.md`, `PRODUCT_ARCHITECTURE.md` |
| TODO/FIXME/simulated-feature sweep | Verified | 4 hits in non-test Go, all intentional (`501` compute=hosted gate, honest "placeholder credentials" comments); 2 honest "not yet" UI strings; zero fake data paths |
| Brand kit audit (Paper + `brand/`) | Verified | `DESIGN_SYSTEM_AUDIT.md` — 82 tokens, 21 Paper pages, SVG/PNG/favicon assets committed |
| Console ↔ CP API coverage | Verified | every console `/v1/*` call maps to a mux route in `cp/server.go` |
| Marketing site audit | Verified | 6 pages, embedded-served by CP; **gap: no OG/Twitter/canonical/JSON-LD, no sitemap/robots** |
| Five assessment docs | Implemented | this file + `PRODUCT_AUDIT.md`, `PRODUCT_ARCHITECTURE.md`, `DESIGN_SYSTEM_AUDIT.md`, `RELEASE_READINESS.md` |

## Gap backlog (prioritized)

| # | Gap | Gate | Status | Notes |
|---|---|---|---|---|
| G1 | Marketing site has no social/SEO metadata, sitemap, or robots | 5 Marketing | Merged | canonical + OG/Twitter + JSON-LD on all 6 pages, `/sitemap.xml` + `/robots.txt` routes, per-page OG images; also fixed stale "hosted NOT SHIPPING" pricing claim → private beta (PR #72) |
| G2 | `PRODUCT.md` missing for design tooling | 3/4 Brand | Merged | `PRODUCT.md` written at root from real repo findings (PR #72) |
| G3 | Email alert channel | 1 Product | PR open | `kind=email` on `AlertChannel` end-to-end (daemon SMTP sender w/ STARTTLS+implicit-TLS, CLI `email:` prefix, MCP tool, console UI, OpenAPI); SMTP config via `SMALLCLOUD_SMTP_*` env — documented in `.env.example` |
| G4 | Scale/production items | 2/8 | Blocked (external) | GCP billing closed → SCALE-05/PROC-01 measurement parked; `deploy/prod/measure.sh` ready |
| G5 | First external GitHub App install | 8 Release | Blocked (external) | NET-06 moat milestone |
| G6 | First paying org | 8 Release | Blocked (external) | COMP-02 fully rehearsed in Stripe test mode incl. live checkout; needs real customer (M4) |
| G7 | Boxlet `ContainerRuntime` backend | 2/7 | Not started | §4.2 substrate, Linux-only; Docker backend is correct for dev, adapter is bounded |
| G8 | CP→Postgres state backend | 2 | Not started | scale item; SQLite+Litestream path is the shipped default |

## Moat register cross-reference

`docs/strategy/moat-register.yaml` remains the source of truth. This tracker
does not restate moat maturity; see register for M0–M6 evidence links.
