# EXP-B — self-host / hosted boundary

Status: approved
Gate: this doc precedes implementation (per-phase design-doc gate)
Plan ref: next-wave EXP-B — "Multi-tenant control plane on org quotas +
BudgetTracker"; line-71 note "EXP-B binary boundary; TLS termination"

## Scoping decision

EXP-B as written mixes two planes. This doc splits it:

**B-self (this phase, ships now)** — everything a self-hosted daemon can
deliver on its own:

1. **Scoped credentials** replacing the single `SMALLCLOUD_API_TOKEN`
   bearer (sub-scope a+b): operator-issued token records, each scoped to an
   org (optionally an app). A scoped token sees/mutates only its scope —
   that's tenant isolation at the credential layer; state/storage/routes are
   already namespaced. `/`, `/ui`, `/metrics` stay auth-gated (ADR-004).
2. **TLS termination**: `SMALLCLOUD_TLS_CERT`/`SMALLCLOUD_TLS_KEY` serve
   HTTPS — bearer tokens and `[env]` secrets stop traveling cleartext (F8).
3. **Compute-isolation surface** (sub-scope c): Docker socket is
   root-equivalent — self-host lever is `DOCKER_HOST` to a rootless/Podman
   socket plus a `smallcloud doctor` check that reports rootful-vs-rootless.
   Rootless builds/microVM remain operational controls, not daemon code.
4. **MCP binary boundary**: verified, not built — `agent.Serve` already runs
   on `DaemonClient` (cli.go); no daemon internals cross the MCP wire. The
   `Backend` interface is the boundary contract tests pin.

**B-hosted (documented, not built)** — needs a hosted control plane that
doesn't exist yet: Stripe billing (d), managed Litestream buckets (e),
`deploy --cloud` (f), webhook relay for non-exposed daemons (g). The scoped-
token model below is the shape the hosted plane reuses: org-scoped tokens
minted by the control plane, verified locally by the daemon.

## Design

### `daemon/tokens.go`

- `TokenRecord{ID, Label, OrgScope, AppScope, CreatedAt, Revoked}` —
  the plaintext secret is shown once at mint; only `sha256(secret)` persists
  in `DaemonState.Tokens`.
- Mint format `sc_<id>_<random>`; lookup hashes the presented secret —
  state.json never holds usable credentials.
- Scope semantics: `OrgScope="*"` = admin (equivalent to env token);
  `OrgScope=<org>` limits every route to that org; `AppScope` further
  narrows to one app. Read routes honor the same scope.
- Management: `PUT/DELETE/GET /v1/tokens` — admin-only (env token or `*`
  scope). Revoke by ID. CLI `token create|list|revoke`; agent
  `token_create|token_list|token_revoke` tools for parity.

### Enforcement (middleware, not per-handler)

After bearer resolution, the middleware attaches the scope to request
context, then derives the request's target org/app from, in order: `{org}`
path segment → `?org_id=`/`?app_name=` query → buffered JSON body's
`org_id`/`app_name` (body re-set after peek; uploads exempt — org/app are in
the path). `scope.OrgScope != "*" && scope.OrgScope != targetOrg` →
`403 FORBIDDEN`. Same for AppScope when set. Requests naming no org (list
apps, list bindings) are org-filtered at response time for scoped tokens —
`/v1/apps` returns only the scoped org's apps.

### TLS

`serve` checks `SMALLCLOUD_TLS_CERT`+`SMALLCLOUD_TLS_KEY` → `ServeTLS`.
Non-loopback bind without TLS AND without token already refuses (EXP-0);
with token-but-no-TLS on a non-loopback bind, log a loud warning once —
self-host operators may legitimately sit behind their own terminator.

### Doctor check

`smallcloud doctor` reports `docker_isolation: rootful|rootless|unknown`
from `DOCKER_HOST` / `docker info` rootless flag — makes sub-scope c
checkable rather than aspirational.

## Tests

- Scoped token: org-a token gets 403 on org-b mutate AND read; `*` sees all;
  app-scoped token 403s a sibling app in the same org.
- Mint → only hash persisted (`state.json` grep has no secret).
- `/v1/tokens` requires admin scope (scoped token gets 403).
- `/v1/apps` filtered to scope.
- TLS: serve with cert+key presents TLS (httptest.NewTLSServer equivalent
  or listener-level assertion).
- Boundary pin: `agent.Backend` is satisfied by `*cli.DaemonClient` shape —
  a compile-time interface assertion test.

## Non-goals

Stripe, managed buckets, `deploy --cloud`, webhook relay, per-request
rate-limit-per-token, token TTL/rotation policies (v2).
