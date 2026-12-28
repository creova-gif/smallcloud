# PRODUCT.md — SmallCloud

Product truth for design and engineering work. Design system detail lives in
`brand/` and the Paper workspace `01M8HPGJS1WXFXV2BH9X1C4AHA`.

## What it is

SmallCloud is a self-hostable PaaS for micro-SaaS and small software teams.
A Go daemon runs apps in Docker containers behind Caddy (auto-HTTPS,
blue/green + canary deploys), persists per-app SQLite via Litestream to
object storage, and enforces hard monthly budget circuit breakers. A Go
control plane (`cp/`) brokers accounts, orgs, Stripe billing, daemon
tunnels, exports, and serves the marketing site and operator console. A CLI
and an MCP agent surface are first-class deploy paths.

## Who it's for

Solo founders, indie hackers, and AI-coding builders shipping apps at
~1–100k req/day who want deploy-to-HTTPS in minutes with a hard spend cap —
without Kubernetes or a cloud bill surprise.

## Positioning

- Self-hosted first: two binaries, no Kubernetes, no VPC ceremony.
- The budget cap is the product's signature: spend is a first-class object,
  enforced mechanically at 100%, not an alert.
- Agent-first: MCP (stdio + HTTP) deploy path with per-call scoped tokens.
- Honest by design: degraded states say so; exports are complete or
  explicitly partial. Data portability is a feature, not a hostage.

## Surfaces

| Surface | Path | Mode |
|---|---|---|
| Marketing site | `cp/site/` (embedded, served at `/`) | Persuade |
| Operator console | `cp/console/index.html` (served at `/console`) | Operate |
| Daemon UI | `daemon/ui.go` (embedded `/ui`) | Operate |
| CLI help/output | `cli/` | Operate |

## Business model

Open-core: MIT-licensed self-hosted core; hosted control plane in private
beta ($/app/mo via Stripe, per `docs/commercial/PRICING.md`).
