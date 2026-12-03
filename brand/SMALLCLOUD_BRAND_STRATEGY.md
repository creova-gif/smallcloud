# SmallCloud — Brand Strategy

**Classification:** Approved design
**Paper reference:** `01 / Product Strategy` (p-2-0), file `01M8HPGJS1WXFXV2BH9X1C4AHA`

## Purpose
Define what SmallCloud is, who it serves, and the single claim the brand makes in market.

## Positioning
> Lightweight, budget-controlled application infrastructure for developers and small teams.

Not a smaller AWS — the simplest path from repository to running application, with a hard monthly spend cap enforced by the platform itself. Owns the category **simple, cost-controlled infrastructure for small software**.

## Audience
| Tier | Who |
|---|---|
| Primary | Independent developers, indie hackers, micro-SaaS, AI-native builders |
| Secondary | Agencies, startup teams, small business, education |

## Problem → Promise → Proof
- **Problem:** Deployment is easy; operating it and cost surprises are not.
- **Promise:** Deploy simply. Know exactly what you spend.
- **Proof:** Monthly hard caps · org quotas · single Go binary · MIT license.

## Differentiation
The **budget circuit breaker** — traffic stops at the monthly cap. No other self-hosted deploy tool makes spend a first-class operational control rather than a billing surprise.

Architecture proof points: Go control plane, Docker/OCI, Caddy edge, SQLite + Litestream. One binary, no Kubernetes.

## Brand attributes
Plain-spoken · honest about limits · operationally calm · precise, never hyped.

## Claims discipline
Never claim: zero downtime, zero data loss, or a guaranteed "30-second deploy" (unverified end-to-end). Spend figures shown in UI are *metered estimates*, labeled as such.
