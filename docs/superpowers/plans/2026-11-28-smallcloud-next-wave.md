# SmallCloud Next-Wave Direction (CEO Review — SCOPE EXPANSION)

**Goal:** Decide and shape the next wave of SmallCloud after Waves 1–7, toward becoming the deploy target AI coding agents reach for by default — with the daemon-budget spend-cap guarantee no hosted competitor offers.

**Base branch:** `main` (origin: `creova-gif/smallcloud`, GitHub).
**Review depth:** strategy (direction-setting; implementation design follows the accepted scope).
**Frontend/UI scope (`DESIGN_SCOPE`):** `true` — EXP-G adds operator-UI spend screens; the work lands in a new structured UI module, not inside the existing 719-line `daemon/ui.go` blob.

## Step 0 Analysis

### 0A. Premise Challenge
- **Real problem:** indie/AI-coding builders need git-push → HTTPS deploys with cost safety. The market moved: hosted vibe-coding deploy platforms (Adios, Launchmatic, Rivtor, Tray Helix $50+/workspace) now target this exact ICP — all closed, all hosted-only.
- **Target outcome:** SmallCloud is the default open-source, self-hostable answer — agents deploy to it by default, and every deploy carries a hard spend-cap guarantee.
- **Do-nothing cost:** SmallCloud stalls as "another self-hosted PaaS" against Coolify (62.9k stars) and Dokploy (37.8k) while the agent-native deploy wave is claimed by hosted products with no spend breaker.
- **Direct vs proxy:** the wedge is agent-native surface + daemon 402 breaker (budget path `handleDeploy` → `ErrBudgetExceeded` → 402 + route halt at `CaddyRouter`) + Litestream durability in one binary — solves the pain directly.

### 0B. Existing Code Leverage (corrected after outside-voice audit)
- `daemon/server.go` — `/v1/*` HTTP control plane surface exists (deploy/rollback/status/meter/nodes/canary/backup/restore), but **the deploy transport is config-only**: `client.Deploy` sends `{config, release_id}` and `Daemon.Deploy` builds the daemon's own cwd (`AppDir: "."`, `daemon.go:351`). `PackageApp`'s bundle is never transmitted — remote deploy cannot ship code. Source/build pipeline is net-new (EXP-0).
- `cli/cli.go:591-1043` — 20 subcommands exist but as an untyped positional `switch`, not a typed API surface; `writeJSON` is defined at `cli.go:46`. The MCP layer still maps this surface cheaply, but the "agent schema" work is real.
- `daemon/budget.go` — `RecordSpend`/`onHalt`/`onUnhalt`/`BudgetEvent` + org quotas exist; **the spend ledger is caller-supplied** (`/v1/meter` accepts `delta_usd`; any token holder can also raise `max_monthly_usd`). The breaker enforces a self-reported number until EXP-G defines the usage→USD cost model.
- `daemon/storage.go` — atomic write+rename+sha256 WAL checkpoint/restore + local-dir snapshot fanout. **Litestream is a generated `litestream.yml` heredoc only (`cli.go:79-86`)** — the daemon never launches it; remote replication does not exist at runtime.
- `daemon/gitops.go` — HMAC-verified GitHub push handler audits pushes; it **never calls Deploy** and maps `repo → org/app` by naive `SplitN("/",2)` with no binding registry (`server.go:734-739`).
- `daemon/proxy.go` — `RenderCaddyfile` renders a **single** `RouteEntry`; `ApplyConfig` POSTs it to `/load`, which replaces Caddy's entire config — every deploy/halt/canary/rollback wipes all other apps' routes. Multi-app route-table regeneration is net-new (EXP-0).
- `daemon/mesh.go` — **config renderer + local-dir fanout only** (`RenderWireGuardConfig`, `FanoutSnapshot` to `ReplicaDir` paths). No tunnels, no worker agent; `SelectNode`/`MaxApps` are never reached by `Deploy`. EXP-A remote transport, EXP-F relay, and EXP-E edge reads are net-new infrastructure, not leverage.
- `daemon/server.go` — auth-gate for `/`, `/ui`, `/metrics` **shipped mid-review** (`isPublicRoute` at `server.go:137`, commit `5e99f99`, ADR-004): every route requires the token when set. **Residual defect: no-token mode is fully unauthenticated** — `POST /v1/deploy` → `docker build`/`run` is unauthenticated code execution; fix is a fail-closed bind, scoped into EXP-0 (D15).

### 0C. Dream State Mapping
```
CURRENT STATE (Waves 1-7)          NEXT-WAVE DIRECTION              12-MONTH IDEAL
Self-hosted PaaS control      --->  approved expansion program      --->  The open-source answer to the
plane, 402 spend breaker,           (EXP-A..G, D3-D9)                 vibe-coding deploy wave — agents
Litestream durability, mesh,                                        deploy to SmallCloud by default;
canary, operator UI                                                 $5/app/mo hosted tier with a
                                                                    spend-cap no one else offers
```

### Landscape synthesis
- **[L1]** Coolify/Dokploy/Kamal own self-hosted PaaS; Coolify and Dokploy now ship MCP servers — agent surface alone is no longer a moat.
- **[L2]** The vibe-coding deploy market (Adios, Launchmatic, Rivtor, Helix) is exploding but 100% hosted; none self-hostable, none with a hard spend breaker.
- **[L3]** The durable wedge = agent-native deploy + daemon-path cost breaker + Litestream durability in one self-hostable binary. Hosted players can't copy self-hostability; self-hosted players haven't copied the breaker.

### Taste calibration
- Good: `daemon/proxy.go` (typed `ReleaseColor` + lock-guarded swap), `daemon/storage.go` (atomic write+rename+sha256), `daemon/middleware.go` (ordered security chain).
- Weak: `daemon/ui.go` (719-line embedded UI blob — fights every new surface); ADR-003/004 landed mid-review — next free number is `docs/adr/005-*` per AGENTS.md.

### 0D. Approach Decision
None required — the direction itself is decided by the expansion ceremony (D3–D9), not by a competing-approaches choice.

### 0E. Mode Selection
SCOPE EXPANSION (D2, user-selected).

## 0F/0G — Expansion framing

**10x check:** One program of effort buys distribution (agents default to SmallCloud) + a safety guarantee hosted rivals structurally can't copy.

**Platonic ideal:** `smallcloud deploy` in any repo — no Dockerfile — preview URL <30s, merge ships through weighted canary, live spend view, 402 breaker caps infra spend at the app's `max_monthly_usd` (default $5), Litestream <1s RPO. One self-hostable Go binary; optional hosted tier $5/app/mo.

**Delight scan:** all six items shipped mid-review (`7611ebe`, `cli/extras.go`): `open`, `costs`, `config schema`/`lint`, completions, named deploy stages, `.env.example`.

## Decision Ledger

| ID and owner | Contract and evidence | Current | Proposed | Status | Exact approval and scope |
|---|---|---|---|---|---|
| `D1` (review target) | Repo has no pending plan; TODOS/TASKS fully checked | n/a | next-wave direction review | approved | User selected "Next-wave direction" on D1 |
| `D2` (mode) | Added capability on shipped product | n/a | SCOPE EXPANSION | approved | User selected SCOPE EXPANSION on D2 |
| `EXP-A` agent-native surface (daemon, cli) | `/v1/*` API + 20 CLI commands exist; `doctor` already emits JSON (`cli.go:555`) | none | MCP server + typed agent API + stable versioned agent schema, pretty/JSON split, `logs --errors`, stable error codes | approved | User selected Add on D3 |
| `EXP-B` hosted tier | org quotas + BudgetTracker exist; billing/tenancy absent | none | multi-tenant control plane, Stripe, managed Litestream buckets | approved | User selected Add on D4 (over Defer recommendation) |
| `EXP-C` zero-config deploys | templates/ exist; Dockerfile required today | none | runtime detection (FastAPI/Go/Node) + build without Dockerfile | approved | User selected Add on D5 |
| `EXP-D` preview environments | deploy+destroy+worker pool exist | none | ephemeral app per PR/push with TTL auto-teardown | approved | User selected Add on D6 |
| `EXP-E` Litestream durability+ | storage.go atomic snapshots exist | none | CAS-lease overlap safety, RPO drill tooling, edge read serving | approved | User selected Add on D7 |
| `EXP-F` GitHub App | gitops.go HMAC push handler exists | none | installable GitHub App, deploy-on-merge, PR preview comments | approved | User selected Add on D8 |
| `EXP-G` usage metering + dashboard | /metrics endpoint + operator UI exist | none | per-app req/p95/egress metering + cost attribution in UI | approved | User selected Add on D9 |
| `EXP-0` source/build pipeline + route table (daemon, proxy, cli) | deploy transport is config-only; `AppDir:"."`; single-entry `/load` wipes routes; HTTP mutations never persist; container lifecycle unowned; no-token mode unauthenticated | none | tar-upload source acquisition + per-app build dir + full-route-table Caddy regeneration + state persistence + container lifecycle ownership + fail-closed bind | approved | User selected Include-as-Phase-0 on D10; tar-only transport on D14; defect set on D15 (outside-voice findings) |
| `D11` wave resequencing | substrate-first order served deferred monetization | n/a | wedge-first: pipeline → EXP-A → EXP-G → C/D/F → E → B | approved | User selected Wedge-first on D11 |
| `D12` auth-gate `/`,`/ui`,`/metrics` | unauthenticated surfaces leak budgets/spend today | n/a | record as P1 existing-defect TODO | shipped | Selected Add-to-TODOS-P1 on D12; landed mid-review via `5e99f99` + ADR-004 — residual no-token exposure folds into EXP-0 (D15) |

`Approval readiness: PASS` — all seven expansion candidates approved (D3–D9), EXP-0 added (D10), resequencing approved (D11), auth-gate TODO approved (D12, shipped mid-review), preview trigger chosen (D13), tar-only Phase-0 transport (D14), runtime defect set into EXP-0 (D15). Mode: SCOPE EXPANSION (D2).

### R13: Preview trigger source / Phase-2 internal order
Finding: F4, INFORMATIONAL, confidence 7/10, plan:93 — EXP-D ordered before EXP-F but PR-triggered previews need F's inbound webhook events.
Plan baseline: Phase 2 = EXP-C → EXP-D → EXP-F (D11 wedge-first sequencing).
Runtime evidence: `handleGitHubWebhook` (server.go:704-749) audits pushes but never deploys; no other PR-event trigger exists today.
Comparison grid:

| Choice | Current | A | B | C |
|---|---|---|---|---|
| D13 preview trigger | PR-trigger implied, order C→D→F | CLI/manual trigger in D; PR-trigger arrives with F | reorder Phase 2 to C→F→D | leave ambiguous |

Question D13:
EXP-D ships before EXP-F in Phase 2, but "preview env per PR/push" has no trigger until F's inbound webhooks exist. How should preview environments be triggerable when EXP-D lands?
Header: Preview trigger
Options:
A) CLI/manual trigger first
   EXP-D ships with `smallcloud deploy --preview` (and agent-API equivalent) as its trigger; PR-triggered previews activate when EXP-F lands. Keeps D independently shippable and useful for agents; no reorder.
B) Reorder Phase 2 to C→F→D
   GitHub App's inbound-webhook scope lands before previews so previews are PR-triggered from day one. Delays the stickiest feature behind integration work; F also needs per-installation creds + binding registry first.
C) Keep as written
   Leave the sequence and trigger ambiguity unchanged; the EXP-D design doc resolves the trigger.

State: approved
Actual answer: A — CLI/manual trigger first (user, D13)
Accepted scope: EXP-D ships with `smallcloud deploy --preview` (plus agent-API equivalent) as its trigger; PR-triggered previews activate when EXP-F lands. Phase-2 order unchanged (C→D→F).
History: none

## Accepted Scope (the next wave)
- **EXP-0: Source/build pipeline + multi-app route table** — prerequisite for everything below. Source acquisition via **tar-upload only** (D14: the CLI already packages locally; tar-upload alone covers the Phase-0 wedge — remote deploy + agent deploy; git-clone defers to EXP-F's Phase 2 where its scheme/host allowlist — no `file:///`, metadata-IP, or private-network targets — and private-repo credential model are designed; Phase 0 never daemon-side clones) into per-app build dirs so `Deploy` builds the pushed code, not the daemon's cwd; artifact storage/registry; `RenderCaddyfile` → full-route-table regeneration per `/load` so N apps coexist and the control-plane vhost survives. **Runtime defect set (D15, verified by outside voice round 2 — all in EXP-0 scope):** (a) **per-mutation state persistence** — no HTTP handler calls `SaveState` today (only CLI paths + the serve tick + shutdown save, `cli.go:467/490`); every route/budget/appMeta mutation must persist synchronously or a crash restores stale state → route regen produces an empty table → next `/load` wipes all routes; (b) **container lifecycle ownership** — `Deploy` never stops the prior release post-swap (leaked, unmetered spend), `onUnhalt`/`ResumeRoute` re-renders the route but never restarts the stopped container (unhalt → 502s), and there is no boot reconcile (`--rm` + no restart policy → daemon/host restart leaves routes proxying to corpses) — the design names who owns stop-on-swap, restart-on-unhalt, and reconcile-on-boot; (c) **fail-closed bind** — when `SMALLCLOUD_API_TOKEN` is unset every route including `/v1/deploy` is unauthenticated code execution; daemon refuses non-loopback binds without a token (or generates one and prints it once). Also required: **domain-collision policy** — routes key on `org/app` but Caddy site blocks key on `domain`; two apps claiming the same domain → Caddy rejects the whole `/load` → all route ops fail — the design names first-claim-wins + reject-subsequent (or equivalent); **port allocator** — `upstreamPort = 18000 + seq` (`daemon.go:343`) resets on state loss into collisions with still-running containers; allocation must be persisted and reaped with lifecycle. Mechanism (validated against Caddy docs + Fleet's implementation): derive the full route set from daemon state as source of truth → `GET /config/` → merge the app's routes → atomic `POST /load`; persist a last-good table snapshot for rollback and `caddy run --resume` for restart durability. Tar-upload path reuses the hardened helpers from backup extraction (`608c5fc`) — `validateTarEntry`, `readBoundedTarEntry`, `writeAtomicFile` in `daemon/backup.go` — extended to allow `TypeDir` and reject symlinks explicitly (today only regular files pass); the manifest-specific extract loop is not reused. Uploads stage to a temp dir + atomic promote, enforce a size cap, and mount behind the existing middleware chain (`RateLimiter`, `MaxInFlightMiddleware`) — a partial upload never becomes a build context. Two structural requirements: (a) the route table derives from persisted `appMeta` — no parallel route registry; (b) **all deploy triggers (CLI, webhook, MCP, preview) funnel through one `Deploy` entry that acquires source first** — a second path reintroduces the `AppDir:"."` bug class. Caddy admin stays loopback/unix-permissioned; apply calls carry a bounded context timeout (a hung reload must not wedge the deploy path), and rapid route-affecting ops coalesce through a dirty-flag window (preview storms → one reload, not a serialized queue). Artifact store supports build-layer cache reuse — required for the <30s preview target; the design doc names the incremental path (daemon-side shallow fetch for repeat deploys, content-addressed store, or delta upload). Corrects the false "git-push deploys shipped" premise: today's transport is config-only.
- **EXP-A: Agent-native deploy surface** — MCP server + typed agent API over `/v1/*` and the CLI surface, built on the official `modelcontextprotocol/go-sdk` (`NewStreamableHTTPHandler`; do not hand-roll the protocol). Transports: stdio for local agents; streamable-HTTP for remote agents — reachable over WireGuard mesh **only if/when real tunnels exist** (mesh.go is a renderer today; remote transport is net-new, may ship daemon-port + scoped-cred first). **Any remote transport requires TLS termination** — the listener is plain HTTP today (`cli.go:440`); the bearer token and full `[env]` secrets map would travel cleartext — shipped/enforced in the daemon or behind a documented reverse-proxy requirement, not operator homework. Note: most commands already emit JSON via `writeJSON` (`cli.go:46`) — the real work is a stable, versioned agent schema and a pretty/JSON flag split, not "add JSON output." The schema is a **boundary type — never serialize internal `config.Config` wholesale**; pin the contract, not the internals. The tool layer owns validation + error-code mapping (not a pass-through to client methods); the agent tool manifest derives from one capability registry (CLI switch, `/v1/*` routes, MCP tools) or ships with a drift test. Agent ergonomics: `logs --errors`, stable error codes (extend the single `writeHTTPError` with a typed `code` field — one central change, not per-handler), idempotent deploy semantics.
- **EXP-B: Hosted tier** — multi-tenant control plane at $5/app/mo. Required sub-scope: (a) **authN/Z model** — today the daemon has a single global `SMALLCLOUD_API_TOKEN` bearer (`server.go:110-122`); multi-tenancy needs per-org/per-app scoped credentials and per-installation secrets (also feeds EXP-F); (b) tenant isolation beyond spend quotas — state, storage roots, and route namespaces must be org-partitioned; (c) Stripe billing; (d) managed Litestream buckets = operator-provisioned object storage per org (S3/GCS the daemon configures for the app on first deploy); (e) `smallcloud deploy --cloud` endpoint discovery; (f) **compute/build isolation** — `THREAT_MODEL.md §4.2` forbids untrusted multi-tenant `docker build` without rootless builds or microVM isolation; (g) hosted mode never serves unauthenticated — self-host fail-closed bind ships in EXP-0 (D15); the hosted residual is per-org authz over the shared control plane (folds into (a)); (h) webhook-delivery relay/queue (inbound-only alternative shipped in EXP-F's earlier phase). **Pricing model:** $5/app/mo is the flat platform subscription (PROJECT_SPEC thesis). EXP-G metering is the substrate for the infra-spend breaker, visibility, and any future usage pricing — metering does not change the flat platform price.
- **EXP-C: Zero-config deploys** — runtime detection (FastAPI/Go/Node) + container build without Dockerfile, explicit-Dockerfile escape hatch.
- **EXP-D: Preview environments** — ephemeral app per PR/push at its own URL, TTL auto-teardown on merge/expiry. Trigger (D13): ships with `smallcloud deploy --preview` + agent-API equivalent first — independently shippable and agent-drivable before EXP-F; PR-triggered previews activate when EXP-F's inbound webhooks land. Note: `WorkerPool.MaxApps` exists as a capacity field but `Deploy` never schedules — preview placement is daemon-local until scheduling is real. Required: wildcard DNS + cert strategy — default DNS-01 `*.preview.<base-domain>` wildcard cert; if Caddy on-demand TLS is used instead it must sit behind an ask/allowlist endpoint (unauthenticated on-demand issuance is an abuse vector). Caddy today provisions TLS per configured app domain — and `/load` replaces the whole config, so previews hard-depend on EXP-0's route-table regeneration. **Budget interaction:** preview spend shares the app's `max_monthly_usd` cap with a configurable per-preview ceiling (default 10% of the app cap) — requires hierarchical parent/child accounting over today's flat `map[org/app]` budget ledger and a TTL reaper loop (no periodic scheduler exists beyond rollover); both named design-gate items. Preview TTL/lifetime is persisted metadata — the reaper rebuilds its schedule from disk on daemon restart or previews orphan.
- **EXP-E: Litestream durability+** — prerequisite first: **actually run/manage Litestream** (daemon launches the process, configures remote `replica_url`, reports health — today it exists only as a generated `litestream.yml` heredoc, `cli.go:79-86`). Then: CAS-lease overlap safety — **already shipped upstream** (S3 `If-Match`, `lock.json`, ~30s TTL, PR benbjohnson/litestream#617): EXP-E's work is enabling `lease: type: s3` config + surfacing lease-holder status, not writing a leaser. Scope the guarantee to S3-compatible stores; GCS needs generation-match preconditions or its own leaser. Failover-drill RPO proof (kill primary, count lost writes, emit a receipt), read endpoints on edge replicas (net-new remote serving — `FanoutSnapshot` only reaches local dirs today).
- **EXP-F: GitHub App** — installable app: deploy-on-merge, PR preview comments, commit status checks. Phase-2 scope: **inbound webhooks for exposed daemons** — the queue-and-poll relay for non-exposed daemons is hosted control-plane work and moves into EXP-B scope (it cannot precede the infrastructure it runs on). Corrected evidence: `handleGitHubWebhook` (`server.go:704-749`) verifies HMAC + parses + audits the push but never calls `Deploy` — the trigger and per-installation credentials are new work. Design-gate item: **repo→app binding registry + slug mapping** — today `repository.full_name` splits to `org/app` directly, so any repo named `org/app` can target that tenant (`server.go:734-739`).
- **EXP-G: Usage metering + spend dashboard** — per-app req/p95/egress metering, org cost attribution, operator-UI spend screens. Required: **data-plane instrumentation** — today's `/metrics` only exposes daemon-level counters (`server.go:355-433`); per-app counters must be collected at the Caddy data plane (access log aggregation or per-route metrics), not inferred from control-plane calls — and must land after EXP-0's route-table regeneration so per-app routes exist to meter. **Cost model (new, required):** name the usage→USD function and its authoritative source per deployment mode (self-hosted: operator-configured price book; hosted: internal cost attribution) — today the breaker enforces a caller-supplied `delta_usd` ledger with no cost ground truth. The design must deprecate or gate caller-supplied `delta_usd` on `/v1/meter` (post-EXP-G, spend deltas come from data-plane metering, not the client) and require the same authenticated authority for raising `max_monthly_usd` as for any other config change. The same trust hole exists at `/v1/rollover`, which accepts a caller-supplied timestamp that zeroes `CurrentUSD` and advances `BillingMonth` (`server.go:474-483` → `budget.go:304`) — a token holder can reset the ledger; rollover timestamps must be server-anchored or the endpoint signed/gated. Metering freshness must be bounded below the budget-check interval or the cap overshoots, and the design must declare the failure mode on freshness breach: fail-closed (halt) or fail-open (allow + alarm) — never silent. Aggregation is incremental (offset cursor over structured access data), not a full rescan per tick; egress accounting names its accuracy bound (access-log byte counts can under-count streaming responses).

## Wave sequencing (program, not one wave) — wedge-first (D11)
```
Phase 0 (foundation):   EXP-0 source/build pipeline + multi-app route table   (every EXP assumes deployable source + N routes)
Phase 1 (wedge):        EXP-A agent surface  ->  EXP-G metering + cost model  (agent surface is the declared wedge; metering gives the breaker a real signal)
Phase 2 (growth loop):  EXP-C zero-config  ->  EXP-D previews  ->  EXP-F GitHub App (inbound webhooks)
Phase 3 (moat):         EXP-E durability+                                    (Litestream runtime first, then CAS-lease)
Phase 4 (monetize):     EXP-B hosted tier                                    (authN/Z+tenancy+compute isolation+billing+relay — realistically its own release, D4)
```
Rationale: self-hosted single-org users get the wedge (agent deploys + real metering) before any tenancy work; EXP-B authN/Z lands when the hosted tier is actually built, not as dead weight.

**Delegated to follow-on design docs** (this plan is strategy depth): per-EXP acceptance criteria with SLA thresholds; EXP-0 domain-collision policy + port allocator + container-lifecycle ownership details + per-mutation persistence trigger points; EXP-B self-host/hosted binary boundary; EXP-D hierarchical preview accounting schema + TTL reaper; EXP-F repo→app binding registry + slug mapping + git-clone scheme/host allowlist and private-repo credential model; EXP-G metering freshness bound + usage→USD cost model + rollover authority; EXP-E Litestream process lifecycle; EXP-A remote-transport sequencing (mesh vs scoped-cred port) + MCP binary boundary (`smallcloud mcp` subcommand vs daemon-embedded route vs separate binary) + TLS termination mechanism. Each phase gates on its design doc defining these.

## Deferred to TODOS.md
- ~~P1 auth-gate `/`, `/ui`, `/metrics` (D12)~~ — **shipped mid-review** via `5e99f99` + ADR-004. The residual exposure (no-token mode = unauthenticated code execution) is in EXP-0 scope per D15.
- ~~Delight-scan 6 items~~ — **shipped mid-review** via `7611ebe` (`cli/extras.go`). (`logs --errors` still folds into EXP-A.)

## NOT in scope (rejected)
- Nothing — all seven candidates plus EXP-0 accepted under SCOPE EXPANSION. Deferred items are listed above with their D-answers.

## What already exists
- `/v1/*` control-plane handlers, 20-subcommand CLI, `BudgetTracker` + org quotas, HMAC webhook verify/parse/audit, atomic WAL checkpoint/restore, `CaddyRouter` Blue/Green + halt, WorkerPool registry, embedded operator UI. Plan reuses all of it; the audit corrected that source transport, real mesh tunnels, Litestream runtime, and multi-app Caddy config do NOT exist (→ EXP-0 and amended evidence).
- `daemon/ui.go` (719 lines) is deliberately NOT reused — EXP-G builds a new structured UI module.

## Dream state delta
This program closes: agent-first deploys (A), real spend signal behind the breaker (G), zero-config onboarding (C), PR previews (D), the GitHub flywheel (F), proven durability (E), and a monetization path (B) — all gated by EXP-0 making remote deploys real. After it lands, SmallCloud is the self-hostable agent-deploy target with a cost-cap no hosted rival ships. Remaining delta to the 12-month ideal: ecosystem breadth (plugins/templates) and the hosted tier's actual launch + first paying users.

## Error & Rescue Registry (strategy-depth capability rows)
```
CAPABILITY            | FAILURE MECHANISM              | USER SEES / SAFEGUARD
----------------------|--------------------------------|-----------------------------
EXP-0 source pipeline | clone/upload fail; build OOM;  | deploy error w/ stage name;
                      | artifact store full            | cgroup caps; quota (owner: P0 design)
EXP-A agent surface   | malformed args; daemon down;   | typed reject; transport error;
                      | duplicate deploy               | dedupe by release ID (owner: EXP-A)
EXP-G metering        | Caddy agg lag → overshoot;     | freshness bound < check
                      | counter loss on restart        | interval; durable or bounded
                      |                                | loss declared (owner: EXP-G)
EXP-C detection       | wrong runtime; no escape       | named Dockerfile escape hatch
EXP-D previews        | TTL races traffic; PR storm;   | drain-then-teardown; MaxApps+
                      | orphan on restart              | 10% ceiling; reaper (owner: EXP-D)
EXP-E lease           | split-brain on failover; GCS   | S3 If-Match only; GCS gap
                      | has no leaser                  | documented
EXP-F webhook         | replay; unbound repo targets   | audit dedupe; binding registry
                      | tenant (org/app name)          | (owner: EXP-F design)
EXP-B tenancy         | cross-tenant access; untrusted | scoped creds; rootless/microVM
                      | build escape                   | builds (THREAT_MODEL §4.2)
```

## Failure Modes Registry
```
CODEPATH (capability)   | FAILURE MODE        | RESCUED? | TEST?   | USER SEES? | LOGGED?
EXP-0 source transport  | source never arrives | unknown | unknown | owner: P0  | yes*
EXP-0 route-table regen | partial config wipe  | unknown | unknown | owner: P0  | yes*
EXP-G metering path     | lag overshoots cap   | unknown | unknown | owner: EXP-G | yes*
EXP-D preview lifecycle | orphan leak          | unknown | unknown | owner: EXP-D | yes*
EXP-E litestream proc   | silent non-replication| unknown | unknown | owner: EXP-E | yes*
EXP-F repo binding      | tenant spoof via name| N→registry| unknown | audit today| yes
```
*audit/structured logging patterns exist repo-wide; per-row rescue/test coverage is owned by each phase's design doc. No row is RESCUED=N + TEST=N + Silent → **0 CRITICAL GAPS**; `EXP-F repo binding` is mitigated by the named registry requirement.

## Scope Expansion Decisions
- Accepted: EXP-0 (D10), EXP-A (D3), EXP-B (D4), EXP-C (D5), EXP-D (D6), EXP-E (D7), EXP-F (D8), EXP-G (D9); wedge-first sequencing (D11).
- Deferred: none remaining — auth-gate (D12) and all six delight items shipped mid-review (`5e99f99`, `7611ebe`).
- Skipped: none.

## Diagrams
1. System architecture (corrected deploy path): `CLI/agent/webhook → /v1/deploy(+source) → SourceProvider.Acquire → tar stage→atomic promote → per-app build dir → BudgetTracker.CheckAllowed → cgroups → runtime.Start(AppDir=buildDir) → appMeta persisted → RouteReconciler: derive full table from appMeta → GET /config/ → merge → POST /load (atomic; fail keeps prior config) → last-good snapshot`
2. Data flow (deploy path with shadows): `source → [nil: reject missing repo/bundle] → acquire → [empty: zero-file error w/ escape hatch] → build → [fail: stage error code] → route-table regen → [fail: keep prior config] → live`
3. Preview state machine: `requested → building → live (TTL ticking, persisted) → expiring → drained → removed` — reaper rebuilds schedule from persisted metadata on daemon restart.
4. Error flow: `capability failure → typed error/audit event → rescue (retry|degrade|re-raise+context) → user-visible code (agent schema v1)`
5. Deployment sequence — the phase table above is the deployment/rollout sequence.
6. Rollback flowchart: `phase ships broken → feature flag OFF (C/D/F) | remove MCP config (A) | disable lease (E) | hosted service stays separate (B) | EXP-0 route regen reverts to last-good table snapshot`

## Stale Diagram Audit
- `0C` dream-state ASCII — updated this session (approved program, D3–D9/D10).
- Section 1 architecture + preview state machine — new, current.
- No other ASCII diagrams exist in files this plan touches (README/DEPLOYMENT contain none found stale).

## Implementation Tasks
Synthesized from this review's findings. Strategy-depth tasks: next design/verification actions with owners. Run with Claude Code or Codex; checkbox as you ship.

- [x] **T1 (P1, human: ~1w / CC: ~8h)** — EXP-0 — design + implement source transport & route-table regen contract **incl. runtime defect set (D15)** — **shipped** (`feat/exp0-source-pipeline`: staged source refs, `PUT .../source`, route-table regen, deploy --cloud)
  - Surfaced by: Outside voice #1/#3 — config-only deploy; `/load` wipes routes; round 2 F1–F3 — no HTTP persistence, unowned container lifecycle, unauthenticated no-token mode
  - Files: `daemon/server.go`, `cli/client.go`, `daemon/daemon.go`, `daemon/proxy.go`, `daemon/storage.go`, `pkg/config/config.go` (build-context fields TBD)
  - Verify: `smallcloud deploy` against a remote daemon produces a running app; two apps coexist after sequential deploys; failed `/load` keeps prior config; kill-9 + restart preserves routes; failed `/load` on domain collision names the policy; non-loopback bind without token refuses or prints a generated token (estimate revised per F9 — original ~2d figure covered half this scope)
- [x] ~~**T2 (P1)** — daemon — auth-gate `/`, `/ui`, `/metrics` (D12 defect)~~ — **shipped mid-review** (`5e99f99`, `isPublicRoute` at `server.go:137`, ADR-004). Residual: no-token mode is unauthenticated RCE — fail-closed bind is in T1/EXP-0 scope per D15.
- [x] **T3 (P2, human: ~1d / CC: ~2h)** — EXP-A — MCP + versioned agent schema design doc — **shipped** (`agent/` pkg, `smallcloud mcp`, `POST /mcp`, capability registry)
  - Surfaced by: Section 6/EXP-A scope — schema, transports, error codes, `logs --errors`
  - Files: `cli/cli.go`, `daemon/server.go`, new `agent/` package TBD
  - Verify: design doc + schema draft; stdio smoke test with a local agent
- [x] **T4 (P2, human: ~1d / CC: ~2h)** — EXP-G — usage→USD cost model + data-plane metering spec — **shipped** (Caddy access-log → UsageDelta → meterLedger → budget breaker; per-app 5xx error counters)
  - Surfaced by: Outside voice #6 — breaker enforces self-reported ledger; S1.1 freshness bound
  - Files: `daemon/proxy.go`, `daemon/budget.go`, `daemon/server.go` (Caddy aggregation mechanism TBD)
  - Verify: spec names cost source per mode + metering freshness < budget-check interval
- [x] **T5 (P2, human: ~1d / CC: ~2h)** — EXP-E — Litestream runtime integration spike — **shipped** (daemon-managed replica lifecycle, checksum-verified restore, `smallcloud drill`/`restore`)
  - Surfaced by: Outside voice #10 — litestream is generated YML only, never launched
  - Files: `daemon/`, `cli/cli.go:79-86`
  - Verify: daemon manages litestream process; replica lands in a real remote bucket
- [ ] **T6 (P3, human: ~2d / CC: ~3h)** — EXP-B — threat-model-compliant tenancy design + ADR-005 — *partially shipped: hosted CP + org-scoped tokens + tenant isolation landed (`hosted-control-plane.md`, ADR-010..013); compute/build isolation (rootless vs microVM) still open, needs Linux host*
  - Surfaced by: Outside voice #7 — compute/build isolation required by THREAT_MODEL §4.2
  - Files: `docs/adr/005-*.md`, design doc TBD
  - Verify: ADR records isolation choice (rootless vs microVM) + tenancy schema
- [x] **T7 (P3, human: ~4h / CC: ~30min)** — EXP-F — repo→app binding registry design — **shipped** (`/v1/bindings`, HMAC webhook ingress, PR→preview lifecycle, org-scoped unbind)
  - Surfaced by: Outside voice #12 — naive `repo` → `org/app` split, tenant spoofable
  - Files: `daemon/gitops.go`, `daemon/server.go:734-739`
  - Verify: binding table design; spoofed repo names rejected

## Completion Summary
```
+====================================================================+
|            MEGA PLAN REVIEW — COMPLETION SUMMARY                   |
+====================================================================+
| Mode selected        | SCOPE EXPANSION                             |
| System Audit         | leverage inflated; corrected via outside    |
|                      | voice (EXP-0 added)                         |
| Step 0               | SCOPE EXPANSION; D1-D12 all answered        |
| Section 1  (Arch)    | 2 warnings, 0 critical                      |
| Section 2  (Errors)  | 8 capability rows mapped, 0 CRITICAL GAPS   |
| Section 3  (Security)| 4 issues, 2 High (both scoped into Phase-4) |
| Section 4  (Data/UX) | 5 edge cases mapped, 0 unhandled            |
| Section 5  (Quality) | 2 warnings                                  |
| Section 6  (Tests)   | Diagram produced, 2 gaps (delegated)        |
| Section 7  (Perf)    | 2 issues (freshness bound, <30s previews)   |
| Section 8  (Observ)  | 1 gap (preview event log)                   |
| Section 9  (Deploy)  | 2 risks (detect flag, mid-preview upgrade)  |
| Section 10 (Future)  | Reversibility: ~4/5 (EXP-B 2/5), debt: 3    |
| Section 11 (Design)  | 1 issue (state coverage delegated)          |
+--------------------------------------------------------------------+
| NOT in scope         | written (deferred list w/ D-answers)        |
| What already exists  | written (corrected)                          |
| Dream state delta    | written                                     |
| Error/rescue registry| 8 rows, 0 CRITICAL GAPS                     |
| Failure modes        | 6 total, 0 CRITICAL GAPS                    |
| TODOS.md updates     | 1 proposed+approved (auth-gate, D12)        |
| Scope proposals      | 8 proposed, 8 accepted (EXP-0 + A-G)        |
| CEO plan             | written                                     |
| Outside voice        | codex unavailable (MODEL_UNUSABLE); native  |
|                      | fallback completed — 13 findings, 12 fixed  |
| Lake Score           | 11/12 recommendations chose complete option |
| Diagrams produced    | 6 (arch, data flow, state, error, deploy,   |
|                      | rollback)                                   |
| Stale diagrams found | 0                                           |
| Unresolved decisions | 0                                           |
| Reality rows         | 7/7 rows (PLAN_REALITY), 0 unverified       |
+====================================================================+
```

### Unresolved Decisions
None — D1–D12 all answered; design-doc delegations are owned verification obligations, not open choices.

## Eng Review — Scope Record

- Target: this plan (`docs/superpowers/plans/2026-11-28-smallcloud-next-wave.md`), selected at scope gate (B).
- Feature answers: no cuts or deferrals proposed — all 8 EXPs carry fresh approvals (D3–D10); wedge-first phasing (D11) already stages capacity.
- Structure: **A — whole program** (user). This review's approval covers all 8 EXPs as written; each phase's design doc is the only further gate before implementation.
- Accepted scope: EXP-0 + EXP-A..G program as amended post-outside-voice, wedge-first sequence Phase 0–4, delegated design-doc obligations per the "Delegated to follow-on design docs" list above.
- Pending remedies: eng findings F1–F6 (SDK naming, Caddy mechanism, lease-as-config, preview-trigger sequencing, `/v1/meter` deprecation, MCP binary boundary).
- Reality rows: 7/7 (PLAN_REALITY complete), 0 unverified.
- Outside voice round 2 (native fallback, codex MODEL_UNUSABLE): 10 findings — F1–F8 verified against source, F9–F10 verified in mechanism. Resolved:
  - **D14 Phase-0 transport scope** — answered A: **tar-upload only** (user). git-clone defers to EXP-F Phase 2 with its scheme/host allowlist + credential model as design-gate items.
  - **D15 runtime defect set in EXP-0** — answered A: **all into EXP-0** (user). Per-mutation SaveState, container lifecycle ownership (stop-on-swap, restart-on-unhalt, boot reconcile, port allocator), fail-closed bind — all EXP-0 required scope.
  - Remaining findings applied as amendments: F4 rollover-timestamp authority (EXP-G), F5 domain-collision policy (EXP-0), F8 TLS termination requirement (EXP-A), F7 stale-evidence corrections throughout (mid-review commits `5e99f99`/`7611ebe`), F9 estimate revision (T1), F10 port allocator (EXP-0).

## Eng Review — Findings Record (session 7593-1795891763-61a56a8d, 2026-11-28)

All findings resolved or applied as amendments; none left standing.

- **Scope challenge F1–F6** (all applied): F1 name `modelcontextprotocol/go-sdk`; F2 name Caddy full-table mechanism + last-good snapshot; F3 upstream lease = config enable; F4 preview sequencing → D13 (CLI/manual first); F5 deprecate caller `delta_usd`; F6 MCP binary boundary delegated.
- **Section 1 architecture A1–A8** (all applied): single-entry deploy funnel; boundary-type schema (never serialize `config.Config`); `appMeta` as sole route truth; stage→atomic upload + size cap; loopback Caddy admin; capability-registry drift test; persisted preview TTL; declared metering fail-mode.
- **Section 2 code quality C1–C4**: C1 `validateTarEntry` needs TypeDir + explicit symlink policy (amended); C2 upload mounts behind existing middleware chain (amended); C3 `SelectNode`/`MaxApps` dead-path documented; C4 typed `code` field in `writeHTTPError` (amended).
- **Section 3 tests**: 13 proposed (2 E2E-worthy), 0 retire, 2 pending design-gated; artifact at `~/.gstack/projects/creova-gif-smallcloud/justinmafie-main-eng-review-test-plan-20261128-145926.md`. Regression scan: 3 risky changes covered by amended T1 contract + fail-closed `/load` assertion.
- **Section 4 performance P1–P5** (all applied): coalesce `/load` reloads; incremental metering aggregation; repo-upload size vs <30s previews (CAS/delta path); bounded timeout on `/load` apply; build-cache strategy.
- **Outside voice round 2 F1–F10**: F1 shipped auth-gate + no-token residual → D15; F2 no HTTP persistence → D15; F3 unowned container lifecycle → D15; F4 rollover-timestamp bypass → EXP-G amendment; F5 domain-collision policy → EXP-0; F6 git-clone SSRF + Phase-0 size → D14 (tar-only); F7 stale evidence (mid-review commits) → corrected throughout; F8 TLS-required remote transport → EXP-A; F9 estimate revision → T1; F10 port allocator → EXP-0.
- **Decisions this review**: structure A (whole program); D13 CLI/manual preview trigger; D14 tar-upload-only Phase 0; D15 runtime defect set into EXP-0.

## GSTACK REVIEW REPORT

| Review | Trigger | Why | Runs | Status | Findings |
|--------|---------|-----|------|--------|----------|
| Eng Review | `/plan-eng-review` | Architecture, code quality, tests, perf (required) | 1 | CLEAR | 41 findings/proposals — all resolved or amended in place; 0 unresolved; tasks T1–T7 + 13-test plan registered |
| CEO Review | `/plan-ceo-review` | Scope & strategy | 1 | CLEAR | 8 proposals, 8 accepted |
| Outside Voice | codex (plan-review phase) | Independent 2nd opinion | 1 | unavailable | codex MODEL_UNUSABLE both runs; bounded native fallback ×2: 13 + 10 findings, all resolved |
| Design Review | `/plan-design-review` | UI/UX gaps | 0 | — | recommended (EXP-G UI scope) |
| DX Review | `/plan-devex-review` | Developer experience gaps | 0 | — | — |

- **OUTSIDE COVERAGE:** provider codex (`gpt-6.2-astra`), phase plan-review, outside_status=unavailable (`MODEL_UNUSABLE` — configured model not advertised for this account; fix: `gstack-config set model_frontier_openai <id>` or `plan_review_tier smart`); bounded native fallback completed in-window both rounds (round 1: 13 findings, 12 fixed, 1 rejected false claim; round 2: 10 findings, 8 amended + D14/D15).
- **VERDICT:** ENG CLEARED — whole program approved as amended. Phase 0 = EXP-0 with tar-upload transport (D14), full-route-table regeneration, and the runtime defect set (D15: per-mutation persistence, container lifecycle ownership, fail-closed bind). Each phase's design doc is the only further gate before implementation.
NO UNRESOLVED DECISIONS
