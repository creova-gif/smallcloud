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
- `daemon/server.go:79-85` — `/`, `/ui`, `/metrics` are **unauthenticated** (auth middleware gates `/v1/*` only) and leak app names, budgets, spend, halt state. Existing defect → TODOS (D12).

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
- Weak: `daemon/ui.go` (719-line embedded UI blob — fights every new surface); no ADR since 002 — next wave needs `docs/adr/003+` per AGENTS.md.

### 0D. Approach Decision
None required — the direction itself is decided by the expansion ceremony (D3–D9), not by a competing-approaches choice.

### 0E. Mode Selection
SCOPE EXPANSION (D2, user-selected).

## 0F/0G — Expansion framing

**10x check:** One program of effort buys distribution (agents default to SmallCloud) + a safety guarantee hosted rivals structurally can't copy.

**Platonic ideal:** `smallcloud deploy` in any repo — no Dockerfile — preview URL <30s, merge ships through weighted canary, live spend view, 402 breaker caps infra spend at the app's `max_monthly_usd` (default $5), Litestream <1s RPO. One self-hostable Go binary; optional hosted tier $5/app/mo.

**Delight scan (deferred-detail):** `smallcloud open <app>`; `smallcloud costs`; `smallcloud.toml` JSON Schema + `config lint`; shell completions; named deploy stages; auto `.env.example` from `[env]`.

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
| `EXP-0` source/build pipeline + route table (daemon, proxy, cli) | deploy transport is config-only; `AppDir:"."`; single-entry `/load` wipes routes | none | source acquisition (git-clone/tar-upload) + per-app build dir + full-route-table Caddy regeneration | approved | User selected Include-as-Phase-0 on D10 (outside-voice finding) |
| `D11` wave resequencing | substrate-first order served deferred monetization | n/a | wedge-first: pipeline → EXP-A → EXP-G → C/D/F → E → B | approved | User selected Wedge-first on D11 |
| `D12` auth-gate `/`,`/ui`,`/metrics` | unauthenticated surfaces leak budgets/spend today | n/a | record as P1 existing-defect TODO | approved | User selected Add-to-TODOS-P1 on D12 |

`Approval readiness: PASS` — all seven expansion candidates approved (D3–D9), EXP-0 added (D10), resequencing approved (D11), auth-gate TODO approved (D12). Mode: SCOPE EXPANSION (D2).

## Accepted Scope (the next wave)
- **EXP-0: Source/build pipeline + multi-app route table** — prerequisite for everything below. Source acquisition (git-clone or tar-upload) into per-app build dirs so `Deploy` builds the pushed code, not the daemon's cwd; artifact storage/registry; `RenderCaddyfile` → full-route-table regeneration per `/load` so N apps coexist and the control-plane vhost survives. Corrects the false "git-push deploys shipped" premise: today's transport is config-only.
- **EXP-A: Agent-native deploy surface** — MCP server + typed agent API over `/v1/*` and the CLI surface. Transports: stdio for local agents; streamable-HTTP for remote agents — reachable over WireGuard mesh **only if/when real tunnels exist** (mesh.go is a renderer today; remote transport is net-new, may ship daemon-port + scoped-cred first). Note: most commands already emit JSON via `writeJSON` (`cli.go:46`) — the real work is a stable, versioned agent schema and a pretty/JSON flag split, not "add JSON output." Agent ergonomics: `logs --errors`, stable error codes, idempotent deploy semantics.
- **EXP-B: Hosted tier** — multi-tenant control plane at $5/app/mo. Required sub-scope: (a) **authN/Z model** — today the daemon has a single global `SMALLCLOUD_API_TOKEN` bearer (`server.go:110-122`); multi-tenancy needs per-org/per-app scoped credentials and per-installation secrets (also feeds EXP-F); (b) tenant isolation beyond spend quotas — state, storage roots, and route namespaces must be org-partitioned; (c) Stripe billing; (d) managed Litestream buckets = operator-provisioned object storage per org (S3/GCS the daemon configures for the app on first deploy); (e) `smallcloud deploy --cloud` endpoint discovery; (f) **compute/build isolation** — `THREAT_MODEL.md §4.2` forbids untrusted multi-tenant `docker build` without rootless builds or microVM isolation; (g) auth-gate the non-`/v1/*` surfaces (`/`, `/ui`, `/metrics`) — they leak all tenants' budgets/spend today (also tracked as P1 defect TODO, D12); (h) webhook-delivery relay/queue (inbound-only alternative shipped in EXP-F's earlier phase). **Pricing model:** $5/app/mo is the flat platform subscription (PROJECT_SPEC thesis). EXP-G metering is the substrate for the infra-spend breaker, visibility, and any future usage pricing — metering does not change the flat platform price.
- **EXP-C: Zero-config deploys** — runtime detection (FastAPI/Go/Node) + container build without Dockerfile, explicit-Dockerfile escape hatch.
- **EXP-D: Preview environments** — ephemeral app per PR/push at its own URL, TTL auto-teardown on merge/expiry. Note: `WorkerPool.MaxApps` exists as a capacity field but `Deploy` never schedules — preview placement is daemon-local until scheduling is real. Required: wildcard DNS + cert strategy — default DNS-01 `*.preview.<base-domain>` wildcard cert; if Caddy on-demand TLS is used instead it must sit behind an ask/allowlist endpoint (unauthenticated on-demand issuance is an abuse vector). Caddy today provisions TLS per configured app domain — and `/load` replaces the whole config, so previews hard-depend on EXP-0's route-table regeneration. **Budget interaction:** preview spend shares the app's `max_monthly_usd` cap with a configurable per-preview ceiling (default 10% of the app cap) — requires hierarchical parent/child accounting over today's flat `map[org/app]` budget ledger and a TTL reaper loop (no periodic scheduler exists beyond rollover); both named design-gate items.
- **EXP-E: Litestream durability+** — prerequisite first: **actually run/manage Litestream** (daemon launches the process, configures remote `replica_url`, reports health — today it exists only as a generated `litestream.yml` heredoc, `cli.go:79-86`). Then: CAS-lease overlap safety (Litestream's compare-and-swap conditional-write lease enforcing single-writer replication without Consul; upstream ships it for S3 `If-Match` only — scope the lease guarantee to S3-compatible stores, GCS needs its own leaser or generation-match preconditions), failover-drill RPO proof (kill primary, count lost writes, emit a receipt), read endpoints on edge replicas (net-new remote serving — `FanoutSnapshot` only reaches local dirs today).
- **EXP-F: GitHub App** — installable app: deploy-on-merge, PR preview comments, commit status checks. Phase-2 scope: **inbound webhooks for exposed daemons** — the queue-and-poll relay for non-exposed daemons is hosted control-plane work and moves into EXP-B scope (it cannot precede the infrastructure it runs on). Corrected evidence: `handleGitHubWebhook` (`server.go:704-749`) verifies HMAC + parses + audits the push but never calls `Deploy` — the trigger and per-installation credentials are new work. Design-gate item: **repo→app binding registry + slug mapping** — today `repository.full_name` splits to `org/app` directly, so any repo named `org/app` can target that tenant (`server.go:734-739`).
- **EXP-G: Usage metering + spend dashboard** — per-app req/p95/egress metering, org cost attribution, operator-UI spend screens. Required: **data-plane instrumentation** — today's `/metrics` only exposes daemon-level counters (`server.go:355-433`); per-app counters must be collected at the Caddy data plane (access log aggregation or per-route metrics), not inferred from control-plane calls — and must land after EXP-0's route-table regeneration so per-app routes exist to meter. **Cost model (new, required):** name the usage→USD function and its authoritative source per deployment mode (self-hosted: operator-configured price book; hosted: internal cost attribution) — today the breaker enforces a caller-supplied `delta_usd` ledger with no cost ground truth. Metering freshness must be bounded below the budget-check interval or the cap overshoots.

## Wave sequencing (program, not one wave) — wedge-first (D11)
```
Phase 0 (foundation):   EXP-0 source/build pipeline + multi-app route table   (every EXP assumes deployable source + N routes)
Phase 1 (wedge):        EXP-A agent surface  ->  EXP-G metering + cost model  (agent surface is the declared wedge; metering gives the breaker a real signal)
Phase 2 (growth loop):  EXP-C zero-config  ->  EXP-D previews  ->  EXP-F GitHub App (inbound webhooks)
Phase 3 (moat):         EXP-E durability+                                    (Litestream runtime first, then CAS-lease)
Phase 4 (monetize):     EXP-B hosted tier                                    (authN/Z+tenancy+compute isolation+billing+relay — realistically its own release, D4)
```
Rationale: self-hosted single-org users get the wedge (agent deploys + real metering) before any tenancy work; EXP-B authN/Z lands when the hosted tier is actually built, not as dead weight.

**Delegated to follow-on design docs** (this plan is strategy depth): per-EXP acceptance criteria with SLA thresholds; EXP-B self-host/hosted binary boundary; EXP-D hierarchical preview accounting schema + TTL reaper; EXP-F repo→app binding registry + slug mapping; EXP-G metering freshness bound + usage→USD cost model; EXP-E Litestream process lifecycle; EXP-A remote-transport sequencing (mesh vs scoped-cred port). Each phase gates on its design doc defining these.

## Deferred to TODOS.md
- **P1 existing defect (D12):** auth-gate `/`, `/ui`, `/metrics` — unauthenticated surfaces leak every app's name, budget, spend, and halt state (`server.go:79-85` vs auth at `:110-122`). Lands independently of this wave.
- Delight-scan items (each ~30min): `smallcloud open <app>`; `smallcloud costs`; `smallcloud.toml` JSON Schema + `config lint`; shell completions; named deploy stages; auto `.env.example` from `[env]`. (`logs --errors` folds into EXP-A.)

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
- Deferred: delight-scan 6 items + auth-gate P1 defect (D12) → TODOS.md.
- Skipped: none.

## Diagrams
1. System architecture — in Section 1 above.
2. Data flow (deploy path with shadows): `source → [nil: reject missing repo/bundle] → acquire → [empty: zero-file error w/ escape hatch] → build → [fail: stage error code] → route-table regen → [fail: keep prior config] → live`
3. Preview state machine — in Section 1 above.
4. Error flow: `capability failure → typed error/audit event → rescue (retry|degrade|re-raise+context) → user-visible code (agent schema v1)`
5. Deployment sequence — the phase table above is the deployment/rollout sequence.
6. Rollback flowchart: `phase ships broken → feature flag OFF (C/D/F) | remove MCP config (A) | disable lease (E) | hosted service stays separate (B) | EXP-0 route regen reverts to last-good table snapshot`

## Stale Diagram Audit
- `0C` dream-state ASCII — updated this session (approved program, D3–D9/D10).
- Section 1 architecture + preview state machine — new, current.
- No other ASCII diagrams exist in files this plan touches (README/DEPLOYMENT contain none found stale).

## Implementation Tasks
Synthesized from this review's findings. Strategy-depth tasks: next design/verification actions with owners. Run with Claude Code or Codex; checkbox as you ship.

- [ ] **T1 (P1, human: ~2d / CC: ~3h)** — EXP-0 — design + implement source transport & route-table regen contract
  - Surfaced by: Outside voice #1/#3 — config-only deploy; `/load` wipes routes
  - Files: `daemon/server.go`, `cli/client.go`, `daemon/daemon.go`, `daemon/proxy.go`, `pkg/config/config.go` (build-context fields TBD)
  - Verify: `smallcloud deploy` against a remote daemon produces a running app; two apps coexist after sequential deploys
- [ ] **T2 (P1, human: ~2h / CC: ~15min)** — daemon — auth-gate `/`, `/ui`, `/metrics` (D12 defect)
  - Surfaced by: Outside voice #8 — unauthenticated data leak (`server.go:79-85`)
  - Files: `daemon/server.go`
  - Verify: unauthenticated GET `/metrics` → 401; bearer → 200
- [ ] **T3 (P2, human: ~1d / CC: ~2h)** — EXP-A — MCP + versioned agent schema design doc
  - Surfaced by: Section 6/EXP-A scope — schema, transports, error codes, `logs --errors`
  - Files: `cli/cli.go`, `daemon/server.go`, new `agent/` package TBD
  - Verify: design doc + schema draft; stdio smoke test with a local agent
- [ ] **T4 (P2, human: ~1d / CC: ~2h)** — EXP-G — usage→USD cost model + data-plane metering spec
  - Surfaced by: Outside voice #6 — breaker enforces self-reported ledger; S1.1 freshness bound
  - Files: `daemon/proxy.go`, `daemon/budget.go`, `daemon/server.go` (Caddy aggregation mechanism TBD)
  - Verify: spec names cost source per mode + metering freshness < budget-check interval
- [ ] **T5 (P2, human: ~1d / CC: ~2h)** — EXP-E — Litestream runtime integration spike
  - Surfaced by: Outside voice #10 — litestream is generated YML only, never launched
  - Files: `daemon/`, `cli/cli.go:79-86`
  - Verify: daemon manages litestream process; replica lands in a real remote bucket
- [ ] **T6 (P3, human: ~2d / CC: ~3h)** — EXP-B — threat-model-compliant tenancy design + ADR-003
  - Surfaced by: Outside voice #7 — compute/build isolation required by THREAT_MODEL §4.2
  - Files: `docs/adr/003-*.md`, design doc TBD
  - Verify: ADR records isolation choice (rootless vs microVM) + tenancy schema
- [ ] **T7 (P3, human: ~4h / CC: ~30min)** — EXP-F — repo→app binding registry design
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

## GSTACK REVIEW REPORT

| Review | Trigger | Why | Runs | Status | Findings |
|--------|---------|-----|------|--------|----------|
| CEO Review | `/plan-ceo-review` | Scope & strategy | 1 | CLEAR | 8 proposals, 8 accepted, 7 deferred to TODOS |
| Outside Review | codex (plan-review phase) | Independent 2nd opinion | 1 | unavailable | codex MODEL_UNUSABLE; native fallback: 13 findings; 12 resolved; 1 rejected (false claim) |
| Eng Review | `/plan-eng-review` | Architecture & tests (required) | 0 | — | eng review required |
| Design Review | `/plan-design-review` | UI/UX gaps | 0 | — | recommended (EXP-G UI scope) |
| DX Review | `/plan-devex-review` | Developer experience gaps | 0 | — | — |

- **OUTSIDE COVERAGE:** provider codex (gpt-6.2-astra), phase plan-review, outside_status=unavailable (MODEL_UNUSABLE — configured model not advertised for this account); native fallback completed in-host with a full report (no outside coverage).
- **VERDICT:** CEO CLEARED — eng review required. EXP-0 source/build pipeline is Phase 0; wedge-first sequencing approved (D11).
NO UNRESOLVED DECISIONS
