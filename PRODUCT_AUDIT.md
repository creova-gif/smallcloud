# PRODUCT_AUDIT — smallcloud

Audit date: 2026-12-28 · Branch audited: `main` @ `9667eb5`
Method: full repo read of structure, routes, UI surfaces, docs, and
fake/placeholder sweep. Findings cite real files.

## What the product is

SmallCloud is a self-hostable PaaS for micro-SaaS: a Go daemon runs apps in
Docker containers behind Caddy (auto-HTTPS, blue/green + canary), persists
per-app SQLite via Litestream to object storage, and enforces hard monthly
budget circuit breakers. A Go control plane (`cp/`) brokers accounts, orgs,
Stripe billing, daemon tunnels, exports, and serves both the marketing site
and the operator console. A CLI (`cli/cmd/smallcloud`) and an MCP agent
surface (`agent/`) are first-class deploy paths.

Business model (PROJECT_SPEC.md, open-core): free self-hosted core; hosted
control plane at ~$5/app/mo via Stripe.

## Components and maturity

| Component | Path | State |
|---|---|---|
| Daemon (runtime, proxy, budget, gitops, replicas, drills, alerts, audit, export) | `daemon/` (~60 files, heavy test coverage) | Complete & battle-tested; `go test -race` suite is the verify gate |
| Control plane (accounts/orgs/billing/tunnel/relay/export/site/console) | `cp/` | Complete; Stripe billing rehearsed end-to-end in test mode |
| CLI | `cli/` | Complete: deploy/rollback/canary/drill/restore/costs/config/completions/templates |
| MCP agent surface | `agent/` | Complete: stdio + streamable HTTP, scoped tokens |
| Marketing site | `cp/site/` (6 pages + assets, embedded) | Complete content; **missing SEO/social metadata** |
| Operator console | `cp/console/index.html` (1726 lines, single-file) | Complete; every JS API call maps to a live CP route |
| Daemon embedded UI | `daemon/ui.go` | Complete, auth-gated (ADR-004) |
| Brand system | `brand/` (30+ docs, tokens JSON, SVG/PNG/favicon) + Paper file `01M8HPGJS1WXFXV2BH9X1C4AHA` | Complete per `brand/README.md` |
| Deploy configs | `deploy/staging`, `deploy/prod` | Staging live-verified; prod scripts ready, blocked on GCP billing |

## Fake / placeholder / hardcoded sweep (§6 of directive)

Non-test Go hits for TODO/FIXME/mock/demo/placeholder:

- `cp/server.go:643` — `compute=hosted` orgs return **501** until CP-3 worker
  provisioning lands. Honest, fail-closed; documented.
- `cp/buckets.go:14,66` — comments explaining placeholder credentials are
  *refused*, never served. Defensive, correct.
- `daemon/ui.go:285`, `cli/cmd/smallcloud-cp/main.go:109` — same bucket story.

HTML/JS hits:

- `cp/console/index.html:885` — "Email digest is not yet available." Honest
  copy, not a fake feature.
- `cp/console/index.html:1306` — "per-app live utilization is not yet
  exported." Honest degradation note.

Verdict: **no production-facing fake functionality found.** The codebase
discipline (honest degraded states is itself a moat — BRAND TRUST) held.

## Completed vs incomplete vs blocked

- **Completed & verified**: deploy pipeline, gitops webhooks, previews,
  managed auth + share links, env/secrets API with at-rest sealing, budget
  circuit breakers + metering, alerts + signed webhooks, audit log, export
  (incl. multi-daemon merge, PR #68/#69), Stripe checkout→webhook→402-gate
  (PR #70/#71), scheduled DR drills, edge read replicas, GitHub App flow,
  MCP surface, CLI, console, marketing site.
- Cabling docs: `TASKS.md` Waves 1–7 and `TODOS.md` TODO-1..18 all checked.
- **Blocked on externals** (not code gaps): live Stripe production keys +
  first paying org; GCP billing for prod measurement; first external GitHub
  App install.
- **Remaining code gap**: Boxlet runtime adapter (G7) — designed in
  ADR-018, implementation gated on a Linux verification host (boxlet is
  Linux-only). CP→Postgres (G8) was already shipped in PR #11; the
  tracker row was stale and has been corrected. G3 (email alerts)
  merged in PR #74.

## Repo hygiene

- CI: `.github/workflows/ci.yml` + `release.yml`; PR template exists.
- Docs: README, CONTRIBUTING, SECURITY, CHANGELOG (current through
  edge-replicas/GitHub-App work), 18 ADRs, `docs/openapi.yaml` with drift test.
- Tags: v0.1.0–v0.3.0. Open PRs: none. Stale local branches exist but are
  merged work; remote has dependabot + old devin branches (housekeeping only).
- Uncommitted: `PROJECT_SPEC.md` open-source→open-core wording (pre-existing,
  intentional — left untouched).
