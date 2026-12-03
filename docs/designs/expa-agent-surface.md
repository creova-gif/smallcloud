# EXP-A: Agent-Native Deploy Surface — Phase 1 Design

Status: approved-for-implementation
Source: `docs/superpowers/plans/2026-11-28-smallcloud-next-wave.md` EXP-A + delegated obligations
Phase: 1 (wedge), follows EXP-0 (`feat/exp0-source-pipeline`)

## Obligations bound by this doc

| Obligation (plan/delegated) | Decision |
|---|---|
| MCP server over official `modelcontextprotocol/go-sdk` | `smallcloud mcp` subcommand, **stdio only** in Phase 1 |
| Remote transport (streamable-HTTP) | **Shipped** — TLS arrived via EXP-B (`SMALLCLOUD_TLS_CERT/KEY`), opening the F8 gate. `/mcp` mounts on the daemon listener (stateless + JSON responses); each tool call loops back through `d.HandlerWithAuth(token)` forwarding the caller's credential, so scope enforcement runs per call inside the normal middleware path. `/mcp` is exempted from route-level `authorize()` for scoped tokens — the backend re-resolves the credential per call |
| Binary boundary (`mcp` subcommand vs daemon route vs separate binary) | **Subcommand**. MCP tools are a client-side adapter over the `/v1/*` surface via `client.Client` — embedding in the daemon adds a second public boundary before TLS exists; a separate binary complicates release/distribution for zero benefit at this scale |
| Versioned agent schema, never `config.Config` wholesale | `agent/v1` boundary types in `agent/schema.go`; tool inputs are flat primitives mapped *into* internal types |
| Capability registry (or drift test) | `agent/registry.go` is the single source — every agent capability names its CLI command + `/v1` route + MCP tool; `smallcloud manifest` prints it; a drift test walks the mux + CLI switch |
| Stable error codes (extend `writeHTTPError` centrally) | `writeHTTPErrorCode` exists; this phase (a) audits validation/auth boundaries to emit codes, (b) maps daemon sentinel errors → stable `code` in one place (`agent/errors.go` + a `codeForError` helper in server) |
| Idempotent deploy (dedupe by release ID) | `DeployWithSource` returns the recorded result when `release_id` is already in the route's release history — no rebuild, no double-spend |
| `logs --errors` | `smallcloud logs <dir> [releaseID] [--errors]` filters tail to error-pattern lines |
| Pretty/JSON split | MCP tools return structured content only; CLI gains no new formatting in Phase 1 beyond `manifest` (already JSON) |

## Components

```
agent/
  schema.go    — v1 boundary types (DeployInput, DeployResult, StatusResult,
                 LogsInput/Result, BudgetResult, ErrorInfo{code,message})
  registry.go  — []Capability{ID, MCPTool, CLI, Route, Description}
  errors.go    — sentinel-error → stable-code map shared with server.go
  server.go    — buildMCPServer(client) → tool handlers wired from registry
cli/cli.go     — "mcp" (stdio serve), "manifest", "logs --errors"
daemon/daemon.go — idempotent deploy check in DeployWithSource
daemon/server.go — error-code audit on validation boundaries
```

## Contracts

**Tool surface (Phase 1):** `deploy`, `status`, `list_apps`, `logs`, `rollback`,
`budget_get`, `budget_set`, `destroy`, `events`. Each maps 1:1 to an existing
`/v1/*` route; the tool layer validates args (slugs, ranges, required fields)
*before* calling the client — it is not a pass-through.

**Idempotent deploy:** `release_id` already present in the app's route history
⇒ return `{release_id, upstream, domain, color, idempotent: true}` without
rebuilding. A different `source_ref`/`config` with an existing `release_id`
returns `409 RELEASE_EXISTS` — reuse with changed inputs is an error, not a
silent no-op.

**Error codes:** `VALIDATION`, `NOT_FOUND`, `ROUTE_EXISTS`/`RELEASE_EXISTS`,
`BUDGET_EXCEEDED`, `SOURCE_INVALID`, `SOURCE_TOO_LARGE`, `UPSTREAM` (daemon/
runtime failure), `UNAUTHORIZED`. Sentinels (`ErrNoRouteFound`, `ErrSourceInvalid`,
`ErrSourceTooLarge`, `ErrNoStandbyRelease`, budget breaker error) map in one
`codeForError` — handlers pass `error` in, get `(status, code)` out.

## Sequencing

1. `go get github.com/modelcontextprotocol/go-sdk` (pin fetched latest ≥7d)
2. `agent/` package — schema, registry, errors, stdio server
3. `cli` — `mcp`, `manifest`, `logs --errors`
4. `daemon` — idempotent deploy, `codeForError` boundary audit
5. Tests: drift (registry == CLI switch == mux routes), schema boundary
   (no `config.Config` leak — reflect over exposed fields), idempotent
   deploy (dup releaseID no-op / conflict 409), `logs --errors` filter,
   MCP tool call through stdio transport (in-memory client/server pipe)
6. `gofmt`, `go vet ./...`, `go test -race ./...`

## Explicitly out of scope (Phase 1)

- Streamable-HTTP MCP transport, TLS termination, scoped credentials — EXP-B
- Mesh-based remote access — blocked on real tunnels (plan §24)
- AuthZ on tool calls — stdio inherits the operator's daemon token
