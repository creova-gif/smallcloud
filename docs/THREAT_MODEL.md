# SmallCloud Threat Model

This document describes SmallCloud's security assets, trust boundaries, STRIDE threat matrix, implemented mitigations, and residual operational risks. Every control referenced below maps directly to the current Go codebase (`pkg/config`, `pkg/core`, `pkg/detect`, `daemon`, `cli`, `cp`, `agent`).

## 1. Assets

| Asset | Description | Primary Locations |
| --- | --- | --- |
| **Tenant Data (`org_id` / `app_name`)** | Per-tenant application configuration, routes, canary weights, spend records, and audit events. | `pkg/config/config.go`, `daemon/daemon.go`, `daemon/budget.go` |
| **SQLite WAL Replicas & Snapshots** | Tenant `replica.db`, generation snapshots (`snapshot-<N>.db`), and `.sha256` checksum sidecars. | `daemon/storage.go`, `daemon/backup.go` |
| **Control-Plane State** | Persisted daemon state (`state.json`), fallback backup (`state.json.bak`), and integrity sidecar (`state.json.sha256`). | `daemon/daemon.go` |
| **API & Webhook Secrets** | `SMALLCLOUD_API_TOKEN` (Bearer auth), `SMALLCLOUD_GITHUB_WEBHOOK_SECRET` (inbound GitOps), `SMALLCLOUD_WEBHOOK_SECRET` (outbound budget alerts), the Stripe webhook endpoint secret (`whsec_…`), and release attestation signing secrets. | `daemon/server.go`, `daemon/webhook.go`, `cli/cli.go`, `pkg/core/attestation.go`, `cp/server.go`, `cp/billing.go` |
| **Scoped Credentials** | Per-org/per-app tokens (`sc_*`), single-use share tokens (`sc_share_*`), CP account tokens (`sc_acct_*`), and CP→daemon relay tokens (`sc_cp_*`). Only SHA-256 digests persist; plaintext is shown once at mint. | `daemon/tokens.go`, `cp/store.go` |
| **Tenant Env Secrets** | `[env]` values sealed at rest with AES-256-GCM under `SMALLCLOUD_STATE_KEY`; sealed blobs in `state.json` are unusable without the key. | `daemon/seal.go`, `daemon/daemon.go`, `pkg/config/config.go` |
| **Managed Object Storage** | Operator-configured S3-compatible backend (`SMALLCLOUD_S3_*`) holding per-org replica prefixes; per-org access keys injected into containers only for their own prefix. | `cp/buckets.go`, `daemon/cloudlink.go` |
| **Host & Container Compute Resources** | cgroups v2 CPU/memory limits (`cpu.max`, `memory.max`) and Docker container runtime quotas. | `daemon/cgroup.go`, `daemon/runtime.go` |

## 2. Trust Boundaries

```text
  [CLI / MCP client / Agent / GitHub / Stripe]
                 │
                 ▼  (1) Network edge — daemon TLS (SMALLCLOUD_TLS_CERT/KEY)
                    or upstream terminator; smallcloud-cp likewise
  [smallcloud-cp Control Plane]               (cp/server.go, cp/store.go, cp/billing.go)
     ├─ Account tokens sc_acct_*, orgs, repo→app bindings, console session
     ├─ Stripe webhook (Stripe-Signature HMAC verify, whsec_ endpoint secret)
     ├─ Per-IP signup/webhook throttles; bounded request bodies
     └─ Managed buckets: SMALLCLOUD_S3_* backend, per-org path prefixes
                 │  (2) Authenticated tunnel — daemon polls /v1/tunnel/*,
                 │      presents sc_cp_* relay secret; CP relays tasks
                 ▼
  [Daemon HTTP Server & Middleware]           (daemon/server.go, daemon/middleware.go)
     ├─ RequestID, SecurityHeaders, StructuredAccessLog
     ├─ RateLimit (per-credential synthetic IP on tunnel tasks) + MaxInFlight
     ├─ Credential resolution: env bearer → admin; sc_* scoped token →
     │  TokenScope + per-route authorize(); open local mode still enforces
     │  any presented credential that resolves to a live token
     ├─ Public routes: /healthz /readyz /webhooks/github (HMAC) /v1/gate/*
     └─ MCP: POST /mcp (scoped token; per-tool re-auth on loopback backend)
                 │
                 ▼  (3) Control-Plane Validation & Budget Circuit Breaker
  [Daemon Core, Config, BudgetTracker, SourceStore]  (pkg/config, daemon/budget.go, daemon/source.go)
     ├─ validateTenantSlugs / IsValidSlug, unsafeEnvKeys, Caddy token checks
     ├─ ErrBudgetExceeded / ErrOrgQuotaExceeded (HTTP 402); aggregate preview cap
     ├─ Source staging: tar validation, chunk ledger, maxChunkSessions,
     │  maxSourceNamespaces; preview slugs verified unclaimed
     └─ Env sealing: AES-256-GCM under SMALLCLOUD_STATE_KEY (daemon/seal.go)
                 │
                 ▼  (4) Runtime, Proxy & Persistence Boundary
  [WorkerPool / DockerRuntime / CgroupManager / CaddyRouter / StorageManager]
     ├─ DockerRuntime (--cpus, --memory, 127.0.0.1 binding) & CgroupManager
     ├─ CaddyRouter / RenderCaddyfile (full route table; halted 402 routes)
     └─ StorageManager & Backup Bundles (.sha256 sidecars, tar-bomb bounds)
```

## 3. STRIDE Threat Matrix & Mitigations

### Spoofing

| Threat | Mitigation | Implementation |
| --- | --- | --- |
| Unauthorized control-plane API calls | Constant-time credential verification (`subtle.ConstantTimeCompare`) on all routes when `SMALLCLOUD_API_TOKEN` is set; only `/healthz`, `/readyz`, the HMAC-verified `/webhooks/github`, and the share-token `/v1/gate/*` forward-auth check (which performs its own `sc_share_*` validation) stay open. Accepts Bearer tokens or HTTP Basic auth (token as password) so browsers can reach `/`, `/ui`, and `/metrics`. | `Daemon.HandlerWithAuth`, `hasValidCredentials`, `isPublicRoute` (`daemon/server.go`) |
| Forged inbound GitHub push webhooks | Mandatory `SMALLCLOUD_GITHUB_WEBHOOK_SECRET` check and HMAC-SHA256 verification (`X-Hub-Signature-256`) using `hmac.Equal`. | `Daemon.handleGitHubWebhook` (`daemon/server.go`), `VerifyGitHubSignature` (`daemon/gitops.go`) |
| Forged outbound budget/alert webhooks | Outbound webhook payloads are signed with HMAC-SHA256 (`SMALLCLOUD_WEBHOOK_SECRET`) in the `X-SmallCloud-Signature-256` header. | `SignPayload`, `WebhookNotifier.Notify` (`daemon/webhook.go`), `cli/cli.go` |
| Tampered or unauthenticated release artifacts | Release metadata (`OrgID`, `AppName`, `ReleaseID`, `ArchiveSHA256`, `SignedAt`) is signed and verified with HMAC-SHA256 (`sha256=<hex>`) using `hmac.Equal`. | `ReleaseAttestation`, `SignReleaseAttestation`, `VerifyReleaseAttestation` (`pkg/core/attestation.go`) |
| Cross-tenant use of scoped credentials | `sc_*` tokens persist only SHA-256 digests (plaintext shown once at mint); lookup compares digests under `subtle.ConstantTimeCompare`, revoked tokens fail, and every route re-checks Org/App scope via `authorize`. Relay credentials (`Relay=true`) never satisfy the open-mode shortcut and are revoked on cloud unlink/relink. | `MintToken`, `LookupToken`, `hasUserTokens`, `authorize` (`daemon/tokens.go`, `daemon/server.go`) |
| Privilege escalation through the CP tunnel | Relayed tasks present a per-daemon `sc_cp_*` secret that resolves to a scoped (non-admin) `TokenScope`; `handleRelay` re-applies the hosted-compute isolation gate, and open-mode daemons still enforce any presented credential that resolves to a live token. | `cp/store.go`, `daemon/cloudlink.go`, `cp/server.go`, `daemon/server.go` |
| Forged Stripe billing events | `Stripe-Signature` header verified as HMAC-SHA256 over `timestamp.body` against the `whsec_` endpoint secret with a timestamp tolerance window before any subscription/metering state changes; events are ordered by `created` so stale deliveries cannot roll state back. | `verifyStripeSignature`, `handleStripeWebhook` (`cp/billing.go`, `cp/server.go`) |
| End-user access to private (unlisted) apps | `/v1/gate/*` is a Caddy `forward_auth` target that validates `sc_share_*` tokens against per-app SHA-256 hash lists with constant-time compare; mint/revoke require scoped admin credentials. | `handleGate`, `shareTokenValid`, `handleMintShare`, `handleRevokeShare` (`daemon/gate.go`, `daemon/server.go`) |
| MCP tool-call privilege escalation | `POST /mcp` requires a scoped credential; it is exempt from route-level `authorize` only because the JSON-RPC envelope carries no org/app — each tool call re-presents the credential through the loopback backend where per-route scope enforcement applies. | `daemon/server.go`, `agent/server.go` |

### Tampering

| Threat | Mitigation | Implementation |
| --- | --- | --- |
| Silent corruption or tampering of SQLite replicas | Streaming SHA-256 computation via `io.TeeReader`, atomic `os.Rename` with `0o600` permissions, `.sha256` sidecars, and pre-restore verification returning `ErrChecksumMismatch`. | `StorageManager.SyncWAL`, `StorageManager.VerifySnapshot`, `writeFileAtomicFromReader` (`daemon/storage.go`) |
| Unflushed SQLite WAL state on daemon shutdown | Graceful daemon shutdown invokes `Daemon.SyncAllWAL()` to flush pending SQLite WAL state before exit. | `Daemon.SyncAllWAL`, `ServeWithContext` |
| Corrupted `state.json` on crash or disk fault | `state.json.sha256` checksum verification on load, atomic `.bak` preservation on save, and automatic fallback recovery from `state.json.bak` with `state_recovered_from_backup` audit logging. | `Daemon.LoadState`, `readAndUnmarshalDaemonState`, `Daemon.SaveState` (`daemon/daemon.go`) |
| Malicious or corrupted disaster-recovery bundles | `RestoreBackupBundle` runs `VerifyBackupBundle` first, verifying `manifest.json`, `replica.db`, and `replica.db.sha256` before atomic extraction via `writeAtomicFile`. | `VerifyBackupBundle`, `RestoreBackupBundle` (`daemon/backup.go`) |
| Dynamic linker / runtime injection via `[env]` | Rejects `LD_PRELOAD`, `LD_LIBRARY_PATH`, `DYLD_INSERT_LIBRARIES`, `DYLD_LIBRARY_PATH`, and `LD_AUDIT`, plus NUL bytes and `=`/whitespace in keys. | `unsafeEnvKeys`, `Config.Validate` (`pkg/config/config.go`) |
| Caddyfile configuration injection | Rejects whitespace and Caddyfile control characters (`"`, `'`, `{`, `}`, `;`, `#`) in domains, healthcheck paths, and `replica_url`. | `hasUnsafeCaddyToken`, `Config.Validate` (`pkg/config/config.go`) |
| Tenant env secrets readable from `state.json` | `[env]` values are sealed with AES-256-GCM (random nonce) under `SMALLCLOUD_STATE_KEY` before persistence; load fails closed when sealed values exist without the key, and unseal failures surface as errors rather than plaintext fallback. | `daemon/seal.go`, `Daemon.LoadState`, `Daemon.SaveState` (`daemon/daemon.go`) |
| Malicious source archives or chunk streams | Tar entries are type/size/path validated before promotion; chunk PUTs are serialized per index, bounded by `maxChunkSessions`, accounted in a byte ledger rebuilt from disk on restart, and staging dirs are removed on failure so they cannot leak namespace quota. | `daemon/source.go` |
| Preview-slug takeover of a real app | `DeployPreview` rejects a derived `<parent>-p<id>` slug already owned by a real app or another preview before upserting. | `DeployPreview` (`daemon/preview.go`) |
| Cross-tenant managed-bucket object access | Per-org S3 credentials are injected into containers only on an exact `s3://sc-managed/<org>/` prefix match; the shared backend isolates tenants by path prefix, and provisioning returns 404 until the operator configures `SMALLCLOUD_S3_*`. | `managedReplicaCreds`, `cp/buckets.go`, `daemon/cloudlink.go` |
| Repo→app binding hijack via webhook delivery | Inbound GitHub deliveries are HMAC-verified before routing; for repos claimed by multiple orgs the CP tries each claimant and accepts only the one whose signature verifies, so a squatter claim can delay but not steal deliveries. | `handleGitHubWebhook`, repo-claim failover (`cp/server.go`, `daemon/webhook.go`) |
| Split-brain writes after replica failover | Write authority moves only through CP: promotion requires an account-authed `promote` call that mints a fence token, and the edge confirms only by echoing that token on its wants report from the assigned daemon. The old primary's demotion rides the CP assignments poll plus a scope-checked tunnel fast-path, sets sticky `meta.Demoted` honored by every reconcile path (it can never resume writes), and both sides audit (`edge_promoted`, `edge_demoted`, `edge_promote_failed`) while CP persists a `FailoverReceipt` measuring `split_brain_window_ms`. | `PromoteReplica`, `UpsertReplicaWants`, `handleAppPromote`, `relayReplicaDemote` (`cp/replica.go`), `promoteShadow`, `applyReplicaDemotion`, `handleInternalDemote` (`daemon/edge_promote.go`, `daemon/demote.go`), ADR-016 |
| Traffic-steering upstream injection (P3c, designed) | A CP-supplied `steer_addr` reaching the route table is a new trust edge: the demoted daemon validates scheme (http/https only), rejects userinfo/fragments/whitespace, bounds length, and requires the directive to arrive over the authenticated poll/tunnel channel — same trust level as `demote`. Bounded SSRF surface if CP is compromised (CP could already delete routes); app ports stay loopback-only. | ADR-017 validation rules (to implement with P3c) |

### Repudiation

| Threat | Mitigation | Implementation |
| --- | --- | --- |
| Untraceable deployments, restores, or webhook triggers | Structured `AuditEvent` recording for `gitops_push`, `backup_restored`, `state_recovered_from_backup`, and lifecycle actions. | `AuditLog`, `Daemon.Audit` (`daemon/daemon.go`, `daemon/server.go`, `daemon/backup.go`) |
| Uncorrelated HTTP API requests | `RequestIDMiddleware` validates/propagates `X-Request-ID` (up to 64 `[A-Za-z0-9-_]` chars, or generates a 128-bit random hex ID) and `StructuredAccessLogMiddleware` emits structured `log/slog` records. | `daemon/middleware.go`, `daemon/logging.go` |
| Unattributed billing or token lifecycle events | Stripe webhook processing is signature-verified and `created`-ordered; daemon-side audit events cover deploy/restore/env-reveal/token-adjacent lifecycle actions, and CP relays org audit events for operators. | `handleStripeWebhook` (`cp/billing.go`), `AuditLog` (`daemon/daemon.go`), `handleEvents` (`cp/server.go`) |

### Information Disclosure & Path Traversal

| Threat | Mitigation | Implementation |
| --- | --- | --- |
| Cross-tenant path traversal via `org_id` or `app_name` | Strict slug validation (`^[a-z0-9][a-z0-9-_]{1,62}$`) enforced across HTTP handlers, cgroup paths, storage paths, backup/restore, and runtime containers. | `Config.IsValidSlug` (`pkg/config/config.go`), `validateTenantSlugs` (`daemon/budget.go`, `daemon/cgroup.go`, `daemon/runtime.go`, `daemon/storage.go`, `daemon/backup.go`, `daemon/server.go`) |
| Tar-slip / symlink traversal during backup restore | `validateTarEntry` permits only regular files (`tar.TypeReg`, `tar.TypeRegA`), rejects negative sizes, leading `/`, and `..` after `path.Clean`. | `validateTarEntry` (`daemon/backup.go`) |
| Caching of sensitive control-plane API responses | `SecurityHeadersMiddleware` sets `Cache-Control: no-store` on `/v1/*` and `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer` on all responses. | `SecurityHeadersMiddleware` (`daemon/middleware.go`) |
| XSS, clickjacking, and plugin injection in Embedded Operator Web UI | `SecurityHeadersMiddleware` enforces `Content-Security-Policy` with `object-src 'none'` and `frame-ancestors 'none'`. | `SecurityHeadersMiddleware` (`daemon/middleware.go`) |
| Credential leakage in HTTP access logs | `StructuredAccessLogMiddleware` logs only `method`, `path`, `status`, `bytes`, `duration_ms`, `request_id`, and `remote_addr`, omitting `Authorization` headers, cookies, and payloads. | `StructuredAccessLogMiddleware` (`daemon/logging.go`) |
| Direct network exposure of app container ports | `DockerRuntime.Start` binds container ports strictly to loopback (`127.0.0.1:<port>:<port>`). | `DockerRuntime.Start` (`daemon/runtime.go`) |
| Tenant env values exposed via API or state file | Values are AES-256-GCM sealed at rest; the audited reveal endpoint is the only plaintext path, and access logs omit headers/payloads. | `daemon/seal.go`, `handleAppEnvReveal` (`cp/server.go`), `daemon/logging.go` |
| Scoped-token or share-token plaintext at rest | Only SHA-256 digests persist in `state.json`/CP store; plaintext is returned once at mint. | `daemon/tokens.go`, `daemon/gate.go`, `cp/store.go` |
| Cleartext credentials on non-loopback binds | Daemon and `smallcloud-cp` serve TLS when `SMALLCLOUD_TLS_CERT`/`SMALLCLOUD_TLS_KEY` are set (pair required), and warn on non-loopback cleartext binds. | `cli/cli.go`, `cli/cmd/smallcloud-cp/main.go` |

### Denial of Service

| Threat | Mitigation | Implementation |
| --- | --- | --- |
| API request flooding & rate-limiter memory exhaustion | `RateLimitMiddleware` enforces per-client fixed-window limits (default `600`/min or `SMALLCLOUD_RATE_LIMIT`, exempting `/healthz` and `/readyz`), returns HTTP `429` with `Retry-After: 60`, and caps the map at `maxRateLimiterKeys = 4096` with eviction (`evictLocked`). | `RateLimiter`, `RateLimitMiddleware` (`daemon/middleware.go`), `rateLimitPerMinute` (`daemon/server.go`) |
| Concurrent request saturation | `MaxInFlightMiddleware` caps concurrent in-flight HTTP requests (`SMALLCLOUD_MAX_INFLIGHT`, default `256`) and sheds excess load with HTTP `503` and `Retry-After: 5`. | `MaxInFlightMiddleware` (`daemon/middleware.go`), `daemon/server.go` |
| Oversized request payloads | `http.MaxBytesReader` caps JSON payloads and GitHub webhooks at `1 MiB` (`maxRequestBodyBytes = 1 << 20`) and backup uploads at `64 MiB` (`maxRestoreBodyBytes = 64 << 20`), returning HTTP `413`. | `decodeJSONBody`, `handleGitHubWebhook`, `handleRestore` (`daemon/server.go`) |
| Tar-bomb / oversized metadata entries on restore | `readBoundedTarEntry` wraps tar reads in `io.LimitReader(tr, limit+1)` with `maxManifestBytes = 1 << 20` (`1 MiB`) for `manifest.json` and `maxSidecarBytes = 4096` (`4 KiB`) for `replica.db.sha256`. | `readBoundedTarEntry` (`daemon/backup.go`) |
| Slowloris / stalled HTTP connections | `http.Server` configures `ReadHeaderTimeout: 5s`, `ReadTimeout: 15s`, `WriteTimeout: 30s`, `IdleTimeout: 60s`, and `MaxHeaderBytes: 1 MiB`. | `cli/cli.go` |
| Runaway cloud/compute spend | Hard monthly spend cap (`budget.hard_stop` cannot be disabled; `max_monthly_usd` capped at `10000`) and org quotas trip `ErrBudgetExceeded` / `ErrOrgQuotaExceeded` (HTTP `402`), and halted Caddy routes return `402` with `Retry-After: 3600`. | `BudgetTracker` (`daemon/budget.go`), `Config.Validate` (`pkg/config/config.go`), `RenderCaddyfile` (`daemon/proxy.go`), `daemon/server.go` |
| CPU/memory exhaustion by tenant workloads | cgroups v2 `cpu.max` (`cgroupPeriodMicros = 100000`) and `memory.max`, plus Docker `--cpus` and `--memory` flags (`100..16000` millicores, `64..65536` MiB). | `CgroupManager.Apply` (`daemon/cgroup.go`), `DockerRuntime.Start` (`daemon/runtime.go`), `Config.Validate` (`pkg/config/config.go`) |
| Container fork bombs / PID exhaustion | `DockerRuntime` enforces `--pids-limit 256` on launched containers to prevent process-table exhaustion. | `DockerRuntime.Start` (`daemon/runtime.go`) |
| Source-pipeline resource exhaustion | `maxChunkSessions` (8 per app) bounds concurrent uploads, `maxSourceNamespaces` (1024) bounds store-wide app roots, `PutChunk` writes are serialized per index, and failed uploads remove their staging dirs so they cannot leak quota. | `daemon/source.go` |
| Preview-environment sprawl | Previews carry a persisted TTL (default 24h, max 7d) reaped on schedule and a per-app live cap (`SMALLCLOUD_PREVIEW_MAX_PER_APP`); preview spend shares the app cap and parent spend breaching the aggregate cap halts preview children. | `daemon/preview.go`, `daemon/budget.go` |
| Tunnel and CP request flooding | Webhook deliveries and account creation are throttled per client IP; tunnel task execution is concurrency-bounded; CP request bodies are size-capped; relayed task responses are buffered only up to `maxTaskResponseBytes` (8 MiB). | `cp/server.go`, `daemon/cloudlink.go` |
| Export-bundle exfiltration or staging abuse | CP-side `GET /v1/export` mints a single-use upload token bound to `(daemon, org, 10min TTL)`; the daemon→CP upload endpoint requires the daemon tunnel credential plus that token, caps bodies at 4 GiB, stages to a `0700` temp dir via `.part`+rename, and deletes the file after serving (1h sweeper for orphans). | `cp/export.go`, `daemon/export.go` (`uploadExportBundle`), ADR-015 |

## 4. Residual Risks & Operational Guidance

1. **TLS Termination & Token Configuration**: Both the daemon (`cli/cli.go`) and `smallcloud-cp` (`cli/cmd/smallcloud-cp/main.go`) serve TLS when `SMALLCLOUD_TLS_CERT`/`SMALLCLOUD_TLS_KEY` are set as a pair, and warn on non-loopback cleartext binds. For defense in depth still deploy a TLS-terminating proxy where required, and always set `SMALLCLOUD_API_TOKEN`—when it is empty and no scoped tokens exist, `HandlerWithAuth` leaves routes open (local mode), including the operator UI and `/metrics`, which expose app names, budgets, spend, and halt state. Any presented credential that resolves to a live token is still enforced in open mode, and the fail-closed bind keeps tokenless daemons on loopback.
2. **Host Docker Socket Privilege**: `DockerRuntime` (`daemon/runtime.go`) shells out to the host `docker` binary. Access to the Docker daemon socket is effectively root-equivalent on the host; run the control-plane daemon on a dedicated host or VM, restrict socket permissions, and do not run untrusted multi-tenant `docker build` workloads without rootless Docker or microVM isolation.
3. **Rate-Limiter Keying Behind a Reverse Proxy**: `RateLimitMiddleware` (`daemon/middleware.go`) keys on `r.RemoteAddr` (tunnel tasks use a per-credential synthetic IP). When traffic arrives through a local Caddy reverse proxy, requests share the proxy's loopback address; enforce edge rate limiting in Caddy, set `SMALLCLOUD_TRUSTED_PROXIES`, or size `SMALLCLOUD_RATE_LIMIT` accordingly.
4. **Control-Plane Custody**: `smallcloud-cp` holds account credentials, repo→app bindings, relay secrets, and Stripe webhook state. Compromise of the CP store exposes the ability to relay tasks to linked daemons (bounded by each daemon's scoped `sc_cp_*` token and hosted-compute gate) and to read metering data; protect its state backend and `SMALLCLOUD_S3_*`/Stripe secrets accordingly. Per-org managed-bucket isolation is path-prefix based on a shared backend, not per-org IAM credentials.
