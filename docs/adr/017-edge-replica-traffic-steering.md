# ADR-017: Edge read replicas P3c — traffic steering after failover

- **Status:** Proposed
- **Owner:** Justin Mafie

## Context

ADR-016 shipped fenced failover promotion: CP fences the assignment,
the edge shadow flips RO→RW and takes its own route, and the previous
primary is demoted (route deleted, containers stopped, DB restored).
The verified staging drill (receipt `fence_93fa4eb61d13f2d4`,
`split_brain_window_ms=0`) proved the data-plane flip — but the
*traffic plane* does not follow.

Today each daemon owns a private Caddy whose `/load` replaces its
entire route table. The app's public domain
(`app.example.com`) was served by the **previous primary's** Caddy;
demotion deletes that route, so post-failover the domain resolves to
a Caddy with no matching site — every public request 404s/502s while
the promoted node happily serves on its own edge. The promoted node
*does* install the domain route on its own Caddy, but nothing points
public traffic at that Caddy.

Constraints discovered while designing:

- **App containers publish loopback-only** (`-p 127.0.0.1:port:port`,
  `daemon/runtime.go`). A remote node cannot reach the promoted app's
  port directly; the only cross-node reachable edge is each daemon's
  own Caddy.
- **Daemons do not advertise a public address.** `LinkedDaemon` knows
  nothing about where the daemon is reachable from peers or browsers.
- **CP is the only component that knows both sides** of a failover —
  it must carry the steering directive, exactly like it carries the
  demotion.
- A daemon proxying to a CP-supplied upstream is a new trust edge:
  the directive channel is already authenticated (daemon-authed poll
  + relay-secret tunnel), but the upstream value itself must be
  validated before it reaches the route table.

## Decision

**Proxy-handoff steering: the demoted node's Caddy keeps the domain
and reverse-proxies to the promoted node's advertised edge.** No DNS
changes, no new infrastructure, no publicly exposed app ports.

### Address advertisement

- Daemon config `SMALLCLOUD_PUBLIC_HOST` (optional): the hostname or
  IP this daemon's app edge is reachable at (e.g.
  `apps.example.com`, or a node FQDN). Reported on the replica-wants
  snapshot as `serve_host`; CP stores it on `LinkedDaemon.ServeHost`.
- The **promoted daemon computes a per-app `steer_addr`** at promote
  time and reports it on its want:
  - `SMALLCLOUD_PUBLIC_HOST` set → `steer_addr =
    "https://<host>"` — traffic enters the promoted daemon's Caddy,
    which already holds the domain route (Host header does the
    routing; TLS is the deployment's own cert story).
  - unset → `steer_addr = "http://127.0.0.1:<app-port>"` — correct
    for same-host/LAN staging where loopback is shared; documented
    as not cross-host safe.
- `steer_addr` rides the want report (like `fence_token`), so CP
  always has the freshest value without a new endpoint.

### Steering directive

- On failover close (the second half of the fence cycle, ADR-016),
  CP's demotion payload gains `steer_addr`. The demoted daemon, when
  applying the demotion **and** `steer_addr` is present and valid,
  installs a *proxy route* instead of deleting the route:
  `domain → reverse_proxy steer_addr` with `Host` preserved and
  `tls_insecure_skip_verify` for `https` targets (app-edge certs are
  internal-CA today; a public-CA deployment can drop the skip once
  certs are real — noted as follow-up).
- The proxy route is marked `steered=true` in `RouteEntry` so it is
  distinguishable from a real release route: budget/metrics treat it
  as passthrough, `Status()` reports `steered` honestly, and a later
  failback or redeploy replaces it normally.
- Failback/re-promote reverses the handoff: whichever node currently
  holds `steered` routes releases them when a new fence cycle or a
  fresh deploy lands.

### Validation (the new trust edge)

Before a `steer_addr` reaches `SwapRoute`, the daemon requires:

- scheme ∈ {`http`, `https`}; no userinfo; no fragment; host parses;
  port optional (default 80/443).
- length ≤ 253, no whitespace/CR/LF.
- The directive itself arrives only over the authenticated
  poll/tunnel channel — same trust level as `demote`. A hostile CP
  could already delete routes; proxy-target adds bounded SSRF surface
  (CP-chosen host the edge will forward to). Recorded in
  THREAT_MODEL; mitigated by scheme/host validation and the fact
  that only CP can issue the directive.

### Explicitly out of scope

- **DNS/LB cutover** — external dependency, TTL-bound, and
  unnecessary while a proxy hop exists. Revisit if hop latency or
  the extra Caddy hop becomes measurable.
- **Anycast/shared edge in front of all daemons** — does not exist in
  the deployment model; would be a platform-level project.
- **Publishing app ports on public interfaces** — rejected: turns
  every app port into an exposed surface for a problem the Caddy hop
  already solves.
- **Gitops webhook reachability post-failover** — the promoted node
  may lack `SMALLCLOUD_GITHUB_WEBHOOK_SECRET`; deploys during a
  failover window need CP-relayed deploys (separate ADR).
- **Steering for read-split (P2 GET/HEAD)** — unchanged; this ADR is
  only the failover traffic handoff.

## Consequences

- Public domain keeps serving through the failover: old edge proxies
  → promoted edge → app. One extra Caddy hop (~sub-ms loopback/LAN).
- `split_brain_window_ms` semantics unchanged; steering adds a
  *traffic* window measured separately (`steered_at` on the receipt
  when implemented — receipt schema gains an optional field).
- A demoted node with no `steer_addr` (promoted daemon didn't
  advertise) falls back to today's behavior: route deleted, domain
  dark — honest degradation, audited `steer_skipped`.
- Ops requirement: multi-host deployments SHOULD set
  `SMALLCLOUD_PUBLIC_HOST` on each daemon; without it steering only
  works same-host.
