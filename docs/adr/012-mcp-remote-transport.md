# ADR-012: Remote MCP Transport — Per-Call Credential Re-Resolution
- **Status:** Accepted
- **Owner:** Justin Mafie

## Context

EXP-A shipped the MCP agent surface over stdio only; the streamable-HTTP
transport was deferred until a TLS mechanism existed, because a remote
MCP surface would carry bearer tokens and `[env]` secrets cleartext.
`SMALLCLOUD_TLS_CERT/KEY` landed with EXP-B, opening that gate. The
remaining question was how MCP's session-oriented model maps onto the
daemon's per-request scoped-token enforcement: a JSON-RPC envelope
carries no org/app until an individual `tools/call` is unwrapped.

## Decision

**`/mcp` mounts on the existing daemon listener** via the SDK's
`NewStreamableHTTPHandler` in stateless mode with `JSONResponse` — no
server-side session table; GET/DELETE 405.

**`/mcp` is exempt from route-level `authorize()` for scoped tokens** —
there is nothing to scope-check at HTTP time. Instead the backend is
constructed *per request*: `mcpCredential` mirrors `presentedCredential`
(Bearer token or Basic password), and a loopback `DaemonClient` over an
in-process `handlerTransport{d.HandlerWithAuth(token)}` re-presents that
credential through the full middleware chain on every tool call. Scope
enforcement — including the org/app filtering on `GET /v1/apps` — is
identical to direct `/v1` access.

**The mount point lives on the daemon** (`Daemon.SetMCPHandler`) so the
`daemon` package keeps no dependency on the MCP SDK; `cli` wires the
handler in serve mode.

## Alternatives Considered

- **Per-session credential cache** — a revoked token would stay live
  until session end, and contradicts stateless mode.
- **Org extraction from JSON-RPC params in middleware** — leaks tool
  semantics into HTTP auth and still misses notifications/batches.
- **Separate listener** — a second public boundary with a second TLS
  config for zero benefit.
- **MCP through the CP tunnel relay** — the relay is scoped to `/v1/*`
  request/response tasks; streaming MCP semantics don't fit the task
  envelope.

## Consequences & Failure Modes

- Tool calls are auth-equivalent to `/v1` calls: a revoked scoped token
  dies on the next call, not at session end; audit and rate limiting
  apply unchanged.
- The loopback is a mux dispatch per tool call — negligible against the
  API work each tool performs.
- A misconfigured client that omits credentials gets the same 401 as
  any `/v1` request; no MCP-specific auth surface to keep in sync.
