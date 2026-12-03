# ADR-004: Auth-Gate UI, Metrics, and All Non-Public Routes
- **Status:** Accepted
- **Owner:** Justin Mafie

## Context

`HandlerWithAuth` gated only `/v1/*` when `SMALLCLOUD_API_TOKEN` was set. `/`, `/ui`, and `/metrics` were unauthenticated and exposed every app's name, budget limit, spend, and halt state — an information-leak defect (TODO-12). `/metrics` is additionally sensitive because it carries per-org/app spend gauges.

Bearer tokens alone cannot protect browser pages: navigation requests carry no `Authorization` header, so a Bearer-only gate would make the operator UI unreachable.

## Decision

Invert the check: when `SMALLCLOUD_API_TOKEN` is set, **every** route requires credentials except a small public allowlist — `/healthz`, `/readyz`, and `/webhooks/github` (which authenticates via its own `X-Hub-Signature-256` HMAC check).

Two credential forms are accepted:

1. `Authorization: Bearer <token>` — CLI, scripts, programmatic clients.
2. HTTP Basic auth with the token as the password (username ignored) — browsers get a native login prompt via `WWW-Authenticate: Basic realm="smallcloud"`, and the cached credentials then also authorize the UI's same-origin `/v1/*` fetches. Prometheus `basic_auth` and `bearer_token` scrape configs both work.

## Alternatives Considered

- **`?token=` query parameter**: lets browsers load `/ui` directly but leaks the token into access logs, browser history, and referrer headers. Rejected.
- **Cookie/session login**: a `/login` POST issuing a session cookie. More moving parts (session store, expiry, CSRF) for a single-operator self-hosted tool. Rejected for now; revisit if multi-user auth lands.
- **Separate static login page**: same coverage problem — the UI's `/v1/*` calls still need credentials, which Basic auth already provides end-to-end.

## Consequences & Failure Modes

- Operators must enter credentials once per browser session; the UI's sessionStorage token input remains as a fallback.
- Deployments that scrape `/metrics` must add `basic_auth` or `bearer_token` to the scrape config.
- New routes are auth-gated by default; anything meant to be public must be explicitly added to `isPublicRoute`.
- Basic credentials traverse the wire on every request — TLS termination in front of the daemon remains mandatory for non-loopback traffic (unchanged requirement).

## Update — share-token gate

Private apps later added `/v1/gate/{org}/{app}` to the public allowlist: it is the Caddy `forward_auth` target and performs its own end-user `sc_share_*` check, so it must be reachable without daemon API credentials. `smallcloud serve` also generates a loopback API token when `SMALLCLOUD_API_TOKEN` is unset and refuses non-loopback binds without one.
