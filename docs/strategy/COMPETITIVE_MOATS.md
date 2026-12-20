# Competitive Moats — smallcloud

Machine-readable tracking lives in [`moat-register.yaml`](moat-register.yaml).
This document is the narrative: what we believe is defensible, why, and what
would prove us wrong. Maturity levels follow the register schema
(M0 hypothesis → M6 durable). **Nothing here is claimed beyond its evidence.**

## Product in one paragraph

smallcloud is a zero-ops platform for small software and micro-SaaS: point it
at a container image (or a GitHub repo via gitops), and it runs it on an edge
daemon with SQLite + Litestream replication, budget hard-stops, deploy
verification, and — as of edge-read-replicas P2 — GET/HEAD traffic split to
local read replicas. Self-hostable edge daemon; optional hosted control plane.

**Commercial model:** open-core — the daemon is fully self-hostable; the
hosted tier is priced per app (~$5/app-month rate card already encoded in
`SMALLCLOUD_USD_PER_*` metering defaults). The hard-cap guarantee
(MOAT-COMP-02) is the pricing wedge: incumbents can't offer it without
breaking usage-based revenue.

## Primary moats (in priority order)

### 1. MOAT-PROC-01 — Deterministic deploy-and-verify pipeline (process power)

The strongest moat is not a feature but a *guarantee*: every deploy goes
through one path — schema-compat gate, budget check, atomic release swap,
Litestream replication, rollback — and ends in a verifiable receipt. The
`cli eval-saas` harness proves the loop end-to-end (deploy → mutate → rollback
→ WAL payload verified byte-exact).

Why hard to copy: the value is in the *composition and the failure-mode
coverage*, accumulated through shipped incidents (EXP-0 wedge, metering
shutdown race). A competitor can clone the architecture in a month; matching
the tested edge-case matrix takes far longer.

### 2. MOAT-COMP-02 — Hard-cap billing + sovereign edge (counter-positioning)

Usage-based PaaS pricing structurally cannot offer "your bill will never
exceed $X" — overage revenue is their margin. smallcloud enforces caps
mechanically in `daemon/budget.go` before containers start, and the edge
daemon runs fully self-hosted.

This is counter-positioning, not just pricing: it attracts the segment
incumbents serve worst (cost-sensitive micro-SaaS, regulated/sovereign
deployments) and is uncomfortable for them to match without repricing.

Honest gap: metering exists and is tested; there is **no invoicing/billing
integration yet**. The moat is M2 until a real billing loop exercises it.

### 3. MOAT-SWITCH-03 / MOAT-TRUST-04 — Compounding state + honest degradation

Audit trail, snapshots, gitops bindings, and named degraded states
(`stale`, `missing_binary`, `no_replica`) mean operational history accumulates
in a form competitors' ephemeral platforms don't retain — and the product
*admits* when it's degraded rather than green-lighting it.

Honest gap: retention without a one-command export is hostage-taking, which
violates our own trust moat. `smallcloud export` is the next milestone here.

## Secondary moats (do not over-invest yet)

- **MOAT-SCALE-05 edge read replicas** — real infrastructure as of P1, but no
  traffic is routed to replicas yet. Maturity claim stays M2 until P2 ships
  the Caddy split with a lag guard and we measure latency/cost.
- **MOAT-NET-06 GitHub gravity** — EXP-F P1 gives us App credentials; there
  is no marketplace and no external installs. Per directive §3F, we do **not**
  build community/marketplace features until a demand signal exists.

## Replication challenge (directive §8) — honest assessment

| Horizon | What a funded competitor could reproduce |
|---------|------------------------------------------|
| 24h | Repo layout, README, basic deploy loop |
| 1 week | Litestream replication, budget caps, basic console |
| 1 month | Edge replicas P1+P2, GitHub App auth, metering |
| 6 months | The tested failure-mode matrix, eval harness maturity, drill receipts at production scale |
| Years | Compounding per-tenant operational history + billing trust + ecosystem gravity |

**Weakest assumption to watch:** that customers value the *verified outcome*
enough to pay for it versus "it probably deployed." The eval harness and
drill receipts are how we test this — publish them, don't assert them.

## Maturity gates

- No moat is above **M2** today. Nothing is M3+ because nothing has
  reproducible *external* evidence (production telemetry, paying customers,
  third-party benchmarks).
- A moat graduates M2→M3 only with a documented, rerunnable evaluation —
  see `evaluation` blocks in the register.
- Update the register in the same PR as any capability that changes a moat's
  maturity, evidence, or next milestone.
