# SmallCloud — Product Architecture

**Classification:** Research complete (architecture), Concept exploration (console surfaces)

## System truth (from repo)
- **Control plane:** Go daemon (`smallcloud serve`), single binary, SQLite state.
- **Runtime:** Docker/OCI containers via `SMALLCLOUD_RUNTIME`.
- **Edge:** Caddy reverse proxy, TLS termination, admin API for route sync.
- **Data:** per-app SQLite + Litestream replication to object storage.
- **Deploys:** releases `rel_<id>`, blue-green + canary, health-gated promotion.
- **Budget:** per-app monthly cap + org quota; enforcement at routing layer = the differentiator.
- **Access:** `SMALLCLOUD_API_TOKEN` bearer, trusted-proxy-aware rate limiting, HMAC-signed webhooks.

## Surfaces
| Surface | Tooling | Notes |
|---|---|---|
| CLI `smallcloud` | Go | Primary power path |
| Console | Web UI | The designed experience (this workspace) |
| Daemon API | `/v1/*` REST | Everything the UI does, it does |

## Design constraints honored
- Single-node is v1 truth; multi-node shown as concept only.
- No billing system exists — spend is a *metered estimate*, labeled as such.
- Every destructive path is confirmed and audit-logged.
