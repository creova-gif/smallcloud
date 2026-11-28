# SmallCloud — Positioning

**Classification:** Research complete

## Category
Self-hosted PaaS / lightweight application infrastructure with enforced budget controls.

## For / Who / That / Unlike / Because
**For** developers and small teams **who** want production-grade deploys without platform complexity or cost surprises, **SmallCloud is** a single-binary application platform **that** deploys containers, routes traffic, and enforces a hard monthly spend cap. **Unlike** Vercel/Railway (managed, usage-billed) and Coolify/Dokku (self-hosted, no spend control), **SmallCloud** stops traffic at the budget ceiling — spend is an operational invariant, not an invoice.

## Competitive frame
| Axis | Managed PaaS | Self-hosted tools | SmallCloud |
|---|---|---|---|
| Deploy UX | Excellent | Good | Good |
| Spend control | None (billing alerts) | None | **Hard cap at routing layer** |
| Ops burden | Zero | Medium | Low (single binary) |
| Data ownership | Vendor | Full | Full |

## Messaging hierarchy
1. Small infrastructure. Big possibilities.
2. Deploy simply. Spend predictably.
3. Your apps. Your infrastructure. Your budget.
4. Infrastructure that knows its limits.

## Proof points to always pair
Hard monthly caps per app · org quotas · blue-green + canary · single binary · MIT · SQLite+Litestream recovery.
