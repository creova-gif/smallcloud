# SmallCloud — Commercial Release Readiness Assessment

Branch: `feat/exp0-source-pipeline` · Tree: `READY_FOR_SHIP` (gstack pregate, 2/2 lanes green)
Verification: `go vet ./...`, `gofmt`, `go test -race -count=1 ./...` (432 top-level tests), `go run ./scripts/e2e-smoke` (16-step real-binary loop), `docs/openapi.yaml` drift test, Redocly lint.

This document is the consolidated answer to the CREOVA commercial-readiness directive. Every line distinguishes **verified** (code + test/e2e evidence) from **planned** or **blocked-on-external**.

---

## 1. Feature verification matrix

| Directive item | Status | Evidence |
|---|---|---|
| Git-based deployment | **Verified** | `POST /v1/webhooks/github` (CP) relaying to the daemon's HMAC-validated `/webhooks/github` (`SMALLCLOUD_GITHUB_WEBHOOK_SECRET`), push→deploy + PR→preview in `daemon/gitops*.go`; codeload tarball fetch with SSRF host allowlist; commit statuses posted back via `githubStatusPoster` |
| CLI deployment | **Verified** | `smallcloud deploy` (local + `--cloud` relay path), `deploy --preview`; e2e-smoke steps 7 and 10 drive `deploy --cloud` and the webhook deploy |
| App creation via API | **Verified** | `POST /v1/deploy` and `PUT /v1/apps/{org}/{app}/source` (512 MiB tar bound, content-addressed artifact store + GC) |
| App creation via agent tools | **Verified** | MCP registry (`agent/registry.go`) + stdio (`smallcloud mcp`) + streamable-HTTP `POST /mcp`; scoped tokens enforced per tool call via credential re-presentation |
| Preview environments | **Verified** | `POST/DELETE /v1/preview`, `GET /v1/previews`; PR→preview GitOps flow; preview URL posted back to GitHub as commit-status `target_url` |
| Managed app authentication | **Verified** | `visibility: private` → Caddy `forward_auth` → `GET /v1/gate/{org}/{app}`; `sc_share_*` tokens (sha256-stored, mint-once, revocable) via Bearer/`sc_key` cookie/`?key=` share links; audits `share_minted`/`share_revoked`/`gate_reject` |
| Permissions / private sharing | **Verified** | Scoped API tokens + org-scoped relay tokens + `OrgScope` enforcement; private apps shareable via revocable `sc_share_*` links |
| Database provisioning | **Verified** | Per-app SQLite with litestream replication (`managed_bucket`, `ShutdownLitestream` wired); CP→Postgres is **planned** |
| Storage | **Verified** | `cp/buckets.go` managed buckets; content-addressed source artifact store |
| Custom domains | **Verified** | Domain attach + full route-table render/apply (`RenderRouteTable`/`applyTableLocked` in `daemon/proxy.go`), first-claim-wins domain conflict check, last-good rollback |
| Env vars & secrets | **Verified** | `Env` map + per-deploy injection; `SMALLCLOUD_STATE_KEY` seals values AES-256-GCM at rest (`enc:v1:` prefix, sealed-state load without key refuses, plaintext state migrates on next save); managed write `PUT|DELETE /v1/apps/{o}/{a}/env` (merge/unset + container restart) and audited reveal `POST .../env/reveal` (`env_revealed` records key names only) |
| Logs & metrics | **Verified** | `/v1/logs` tail API, access log (`daemon/accesslog.go`), budget/meter ledger |
| Deployment rollbacks | **Verified** | Release ledger + `deploy {release_id}`; route last-good fallback |
| Resource limits | **Verified** | `CPUMillicores`/`MemoryMB` on `ContainerSpec`, port allocator, bounded output buffers |
| Usage metering | **Verified** | `meterLedger` — flush-on-shutdown, ≤$0.01/app SIGKILL worst case (documented) |
| Cost visibility | **Verified** | `/v1/budget`, per-app budget state surfaced in `list_apps` MCP tool |
| Subscription & billing | **Verified (test-mode)** | `cp/billing.go`, `cp/checkout.go` — Stripe checkout/portal/webhook; needs live keys for production |
| Team workspaces | **Verified** | Accounts→orgs→members in CP store; org-scoped everything; e2e covers account+org+member flow |
| Templates & integrations | **Verified** | `pkg/detect` runtime classification + embedded gallery: `smallcloud templates` lists 3 curated starters; `init --template` scaffolds source + personalized `smallcloud.toml` (cli_test covers alias/full-name resolution, no-clobber) |
| Workload isolation | **Verified (substrate-pending)** | Docker backend behind `ContainerRuntime` interface (Start/Stop/Running/Logs); **Boxlet adapter is the planned §4.2 substrate** (see §4) |
| Compute orchestration | **Verified** | Node pool + placement in CP, tunnel relay, lease-based dispatch; ComputeHarbor assessed (§4) — GPU-spot focus, pattern-relevant not code-relevant |

## 2. Design review (Paper file `01M8HPGJS1WXFXV2BH9X1C4AHA`)

21-page design system: tokens (cloud/sage/mist/ink/pine/mint/evergreen palette; Space Grotesk display, Inter UI, JetBrains Mono, Instrument Serif editorial; 4px spacing scale), core + infrastructure components, high-fidelity console, deployments, budgets, infra/storage, observability + alerts/SLOs, marketing site, DX/CLI, accessibility, engineering handoff.

Parity status: `cp/console/index.html` was rebuilt to the Paper console page (p-B-0). Overview artboard: rail nav w/ budget badge, stat cards, dark BUDGET PROTECTION panel, real audit-events feed via CP `GET /v1/events`, live daemon footer, <860px icon rail. App Detail artboard (XI-0): clickable app rows → detail view with Overview/Releases/Domains/Storage/Settings tabs — traffic-split canary slider, release history + rollback, live log tail, budget-metered panel, litestream/storage state, visibility toggle + share-link mint/revoke, delete — all backed by new CP relays (`GET /v1/apps/{o}/{a}/status|logs`, `POST rollback|canary|shares`, `PUT visibility`, `DELETE shares|app`) verified in `TestAppRelays`. `brand/` is the committed mapping layer. Settings & Secrets artboard (XJ-0): Settings page with org budget cap, API-token list/mint/revoke (CP `GET|PUT|DELETE /v1/tokens` — scope forced to the caller's org, daemon-side `org_scope` ownership proof on revoke, `*` admin tokens unreachable), and per-app env-var *names* (`GET /v1/apps/{o}/{a}/env` — values never leave the daemon). Onboarding empty state (XK-0) + first-deploy checklist (1NC-0, dismissible, resurfaces until first deploy) + type-to-confirm delete dialog (1ND-0). Per-app budget caps are now settable from the console (`POST /v1/apps/{o}/{a}/budget` → daemon `/v1/meter`, `delta_usd` stripped) and live node metrics render org-filtered (`GET /v1/metrics` → daemon `/metrics?org_id=` — daemon-side filter keeps foreign tenants' series off shared daemons). Remaining fidelity work: none blocking — persisted alert rules shipped (Paper 14b: org-scoped RULE/CONDITION/STATE card, `alert_fired`/`alert_resolved` audit transitions, rules in state.json), responsive breakpoints at 1100/860/640px cover tablet+phone, and the Deployments page has a deploy wizard (source .tar upload → `PUT .../source` → `POST /v1/deploy`; empty file redeploys the app's staged source — daemon reuses `meta.SourceRef` when `source_ref` is empty). The Budget page now renders the Paper circuit-breaker layout: per-app spend-vs-cap gauges with ok/warning/hard_stop states, HALTED pills, inline cap editor, and a resume confirm dialog — backed by the new `GET /v1/apps` CP relay (daemon `AppStatus` incl. `budget`, org-filtered by the relay token's scope). An Observability page (Paper 14) renders node counters (requests/errors/uptime/budget-exceeded), merged per-app spend-vs-cap series across orgs, an audit-derived alerts panel, and a live per-app log stream tail.

## 3. Differentiation (vs Vercel / Railway / Render / Fly / Netlify / Supabase)

- **Self-hosted PaaS in two binaries** (CP + daemon over a tunnel) — no Kubernetes, no VPC ceremony; Railway/Render/Fly are all hosted-only.
- **Agent-first surface**: MCP (stdio + streamable HTTP) is a first-class deploy path with per-call scoped-token enforcement — competitors bolt agents onto REST APIs designed for humans.
- **SQLite-per-app + litestream** instead of a shared Postgres cluster — Fly-style simplicity without their machines API complexity.
- **Predictable cost**: flat per-app budgets with a meter ledger vs usage-billing surprise — the Paper budget screen treats spend as a first-class object.
- **Full relay privacy**: workloads stay on the operator's host; CP never sees source or traffic — unique vs all hosted competitors.

## 4. Sibling-repo assessment

- **Boxlet** (`../boxlet`, Rust): OCI-compatible runtime with seccomp→cBPF, cgroup v2 (incl. PSI + blkio), rootless userns, microVM backend, tamper-evident audit — **this is the correct THREAT_MODEL §4.2 hosted-compute substrate.** `ContainerRuntime` is a 4-method interface (`daemon/runtime.go:37`); a `BoxletRuntime` adapter is a bounded, clean addition — gated on Linux hosts (smallcloud dev is macOS-first). Integration design audited against boxlet source and recorded in **ADR-018** (`docs/adr/018-boxlet-container-runtime.md`): lifecycle maps cleanly, `host_port→guest_port` ingress is serve-only upstream (phase-2 dependency), logs via stdio-inherit redirection, image pipeline needs docker→OCI-bundle synthesis. Path: keep Docker for dev, add `SMALLCLOUD_RUNTIME=boxlet` for production Linux daemons; implementation lands in phases, each gated on Linux-host verification.
- **ComputeHarbor** (`../computeharbor`, Go+Python): spot-GPU LoRA orchestration — lease/heartbeat/reaper control-plane patterns mirror our node pool, but workload type (GPU training) doesn't fit smallcloud's HTTP-app model. **Pattern-relevant, not code-relevant**; revisit if GPU apps enter the roadmap.
- **EdgeGate** (`../edgegate`, Rust v1.1.1): zero-secret L7 egress proxy — workloads hold no upstream keys; EdgeGate injects scoped, TTL-checked credentials on the wire after a fail-closed policy pipeline (SSRF resolve-validate, DLP body scan, JSON-RPC method allowlists, mTLS, HMAC/SigV4 signing, tamper-evident audit). Ships `register_boxlet_sandbox` for direct Boxlet integration. **The correct egress boundary for AI-generated apps** — same integration shape as Boxlet: optional `SMALLCLOUD_EGRESS=edgegate`, no hard dep. Path: app containers get an EdgeGate upstream instead of raw egress; per-app pools map to our existing env-injection seam. **Do not make it a dependency** — self-hosters keep direct egress.

## 5. Release gates

| Gate | Status |
|---|---|
| Core workflows end-to-end | ✅ e2e-smoke 16/16: build→CP→account/org/link→daemon→tunnel→deploy--cloud→bind→HMAC webhook→deploy→alerts+channels→preview lifecycle→/mcp |
| Security | ✅ scoped tokens, HMAC webhooks, SSRF allowlists (codeload + tenant webhook targets), relay org canonicalization + path/query escaping, env sealed at rest + toml-parity key rules on the env API, managed app auth, share-token cap, fail-closed bind — all tested |
| API surface integrity | ✅ OpenAPI drift test locks all 62 mux route operations to spec; registry drift test locks MCP tools |
| Billing | ⚠️ code-complete in Stripe test mode; live-mode keys + tax/legal review needed |
| Data protection | ✅ per-org isolation tested; account-scoped org resolution; audit log ring-buffered |
| Backup/recovery | ✅ litestream replication + `/v1/drill` RPO receipt + per-app snapshot restore (`POST /v1/apps/{o}/{a}/restore` → stop → checksum-verified replica overwrite → restart; CLI `smallcloud restore`, console confirm dialog); GCS CAS leases **planned** |
| Docs | ✅ README, DEPLOYMENT.md, openapi.yaml, 18 ADRs, design docs |
| Design fidelity | ✅ console at Paper fidelity: Overview, App Detail (XI-0), Settings & Secrets (XJ-0), Onboarding (XK-0/1NC-0), Budget circuit-breaker, Observability + alert rules/SLOs (14b), Deployments wizard; responsive at 1100/860/640px |
| Demo walkthrough | ✅ e2e-smoke is the scripted agent-creates-app→deploys→shares demo |

**Verdict: private-beta ready** for trusted-team use. **Not commercial-release-ready** until: live Stripe + dunning (ops/config work — the last hard blocker). Not enterprise-ready until additionally: §4.2 Boxlet substrate (or signed-off Docker hardening; design in ADR-018), edge reads at scale, GCS CAS. (CP→Postgres state backend shipped in PR #11 — `SMALLCLOUD_CP_STORE=postgres://dsn`.)

## 6. Deployment-time benchmarks (measured, Apple M5, NoopRuntime)

Reproducible: `go test -run xxx -bench 'DeployPipeline|ColdDeploy|SourceStage' -benchtime 200x ./daemon/`

| Operation | ns/op | Meaning |
|---|---|---|
| `BenchmarkDeployPipeline` | ~130µs | Warm redeploy: validate→stage→AppMeta→route swap+render→persist |
| `BenchmarkColdDeployPipeline` | ~305µs | First deploy of a fresh org/app (new domain, cold tables) |
| `BenchmarkSourceStage` | ~3.1ms | 4-file tar upload → extract → sha256 → CAS promote |

The control-plane deploy path is sub-millisecond; user-visible deploy time
is bounded by source build + container start on the runtime — **no universal
sub-30s claim is made**. Docker-path timing is workload-dependent and
unmeasured here.

## 6. Remaining backlog (prioritized)

1. **Live Stripe config + dunning/tax** (ops, not code — the last commercial blocker)
2. **Boxlet `ContainerRuntime` backend** (§4.2; design in ADR-018; Linux host required for verification)
3. ~~`SMALLCLOUD_EGRESS=edgegate` adapter~~ — **shipped**: daemon injects `SMALLCLOUD_EGRESS_*` env at container start (runtime-only, user keys win, fail-closed config). Per-app EdgeGate `[[workloads]]`/route provisioning is an ops concern (static TOML; `register_boxlet_sandbox` is a library API, not a network endpoint).
4. PR comments on previews (needs GitHub App creds — PAT can't thread)
5. Edge reads at scale, GCS CAS leases (scale items); ~~CP→Postgres~~ shipped PR #11
6. ~~Template gallery~~ — **shipped**: embedded catalog (`templates` pkg), `smallcloud templates` + `init` scaffolding
7. ~~Held drift~~ — **shipped**: `brand/*` and ADR-005..009 are committed

Done since first audit: env-at-rest encryption (`SMALLCLOUD_STATE_KEY`), managed app auth (§7 shipped), deploy pipeline benchmarks (§6 measured), EdgeGate evaluation + `SMALLCLOUD_EGRESS=edgegate` adapter, console→Paper fidelity rebuild, CP `GET /v1/events` relay, template gallery (`smallcloud templates` + embedded `init` scaffolding), alert rules + signed notification channels across daemon/CP/console/CLI/MCP, git bindings + preview lifecycle, security hardening pass (webhook-target SSRF guard, env-key parity, relay escaping, share cap), e2e-smoke extended to 16 steps covering alerts/channels/previews over real tunnels.

## 7. Managed app auth — implementation design (shipped)

Goal: `visibility: private` apps gated at the edge so owners can share apps with colleagues.

- `AppMeta` gains `Visibility string` (`""`/`"public"` default, `"private"`) and `ShareHashes []string` (sha256 of minted `sc_share_*` tokens — never store raw).
- `RouteEntry.Private bool` populated from appMeta during route derivation; `renderCaddyfile` emits, before `reverse_proxy`:
  `forward_auth <daemon-addr> { uri /v1/gate/{org}/{app} }` — daemon gate addr plumbed into `renderRouteTable` beside `healthPaths`.
- `GET /v1/gate/{org}/{app}`: 2xx when app is public or token valid (`Authorization: Bearer`, `?key=` query, or `sc_key` cookie); else 401. On a valid `?key=`, respond 302 to the stripped URL + `Set-Cookie` so links stay clean (forward_auth propagates redirects to the client).
- API surface: `PUT /v1/apps/{org}/{app}/visibility` sets visibility; `POST /v1/apps/{org}/{app}/shares` mints (returns token once); `DELETE /v1/apps/{org}/{app}/shares` revokes by raw token or sha256; OpenAPI + drift test updated; audits `share_minted`/`share_revoked`/`gate_reject`.
- Coverage: `daemon/gate_test.go` exercises the private gate, share mint/revoke, and Caddy `forward_auth` emission.
