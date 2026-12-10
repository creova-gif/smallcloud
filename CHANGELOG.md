# Changelog

All notable changes to SmallCloud are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

### Edge Read Replicas & GitHub App Credentials
- **Edge Read Replicas P1**: Daemons opted in via `SMALLCLOUD_EDGE_READS=1` keep a `litestream restore` loop per app with `storage.read_replicas = true`, serving the release image against the restored SQLite mounted read-only (`SC_READ_REPLICA=1`, `-ro` release suffix). Declared states `syncing|serving|stale|missing_binary|no_replica|error` surface on app status.
- **Edge Read Replicas P2**: Caddy renders a `@reads method GET HEAD` route to the replica upstream when the replica is `serving` and freshness lag is within `storage.read_replica_max_lag_s` (default 30s); all other methods fall through to the primary. A 5s daemon guard re-renders the route table only when the eligibility set changes — stale or unhealthy replicas drop out of routing automatically.
- **GitHub App Credential Model (EXP-F P1)**: `SMALLCLOUD_GITHUB_APP_ID` + private key (inline or `_FILE`) mints RS256 app JWTs and exchanges them for per-installation tokens behind the gitops fetcher/status-poster seams; installation registry persists in `state.json` via webhook events. PAT (`SMALLCLOUD_GIT_TOKEN`) and unauthenticated fallbacks preserved.

## [v0.3.0] - 2026-12-03

### EXP-0 — Source Pipeline, Hosted Control Plane & Operator Surface
- **Source Deploy Pipeline**: Deploy apps straight from source — chunked tar uploads land in content-addressed promoted trees and `pkg/detect` infers build and run configuration from the repository.
- **GitOps Push-to-Deploy**: HMAC-verified `POST /webhooks/github` triggers builds and deploys on push.
- **Preview Environments**: TTL-reaped preview deploys with hierarchical parent-budget aggregation (`reapPreviews`, `preview_cap_halt`).
- **Share-Gated Private Apps**: Access gating for private app routes.
- **Hosted Control Plane (`smallcloud-cp`)**: New `cp/` package and `cli/cmd/smallcloud-cp` binary — accounts and orgs, Stripe checkout and metering, daemon registry with an outbound task tunnel, alerting, backups/restore, and an operator console.
- **MCP Agent Server**: New `agent/` package exposing deploy, status, and cost tools to coding agents.
- **CLI Surface Expansion**: `smallcloud open`, `costs`, `config lint`, shell completions, and named deploy stages; `.env.example` auto-emit on init.
- **Scoped Tokens & Auth-Gate Hardening**: Inverted auth gate — every route requires credentials except `/healthz`, `/readyz`, and `/webhooks/github`; Bearer or HTTP Basic auth covers the UI, same-origin `/v1` fetches, and Prometheus `/metrics` scraping (ADR-004).
- **Env/Secrets API, Alert Rules & Channels, GitOps Bindings**: Operator surface extensions for environment management, alert routing, and repository bindings.
- **Brand Identity & Design System**: `brand/` deliverables — strategy docs, "The Cap" logo system, 82 design tokens, screen specs, and marketing assets.
- **OpenAPI 3.1 Expansion**: `docs/openapi.yaml` extended to cover the control-plane, source pipeline, preview, webhook, and agent surfaces.

### Security, Concurrency & Metering Hardening
- **Chunk-Upload Rate-Limit Anchor**: The chunk-upload rate-limit exemption now matches the exact `PUT /v1/apps/{org}/{app}/source/chunks/{upload}` route shape instead of a `strings.Contains` substring match.
- **Metering Spend Retry**: `meterTick` restores pending spend when `RecordSpend` fails with a non-budget error so a later tick retries; budget-cap errors count as a successful flush.
- **Metering Shutdown Serialization**: `meterFlushMu` serializes the accumulate → record → restore sequence against `flushMetering` shutdown drains, closing the window where pending spend could be dropped.
- **Webhook URL Redaction**: Alert-channel audit events log only `scheme://host` (`auditSafeURL`); legacy `alert_channel_set` events carrying raw webhook URLs are sanitized on `AuditLog.Restore`.

### Security, Concurrency & Operator UI
- **Go 1.25 Toolchain Baseline**: Upgraded the Go toolchain baseline to `1.25` across `go.mod`, CI/Release workflows, Compose, and `templates/go-sqlite/Dockerfile` to remediate Go 1.23 standard-library CVEs (`crypto/tls`, `crypto/x509`).
- **Template Container Hardening**: Hardened `templates/fastapi-sqlite/Dockerfile`, `templates/node-sqlite/Dockerfile`, and `templates/go-sqlite/Dockerfile` with non-root `USER` execution and `HEALTHCHECK` probes.
- **Daemon & Budget Prometheus Metrics**: Added `smallcloud_daemon_uptime_seconds` and `smallcloud_budget_exceeded_total` Prometheus metrics in `daemon/server.go`.
- **HTTP Load Shedding (`MaxInFlightMiddleware`)**: Added `MaxInFlightMiddleware` (`SMALLCLOUD_MAX_INFLIGHT`, default `256`) to cap concurrent in-flight HTTP requests and shed excess load with HTTP `503` and `Retry-After: 5`.
- **Container Fork-Bomb Protection**: Added `--pids-limit 256` to `DockerRuntime` container launches to mitigate PID exhaustion / fork bombs.
- **Dependabot Configuration Cleanup**: Cleaned up `.github/dependabot.yml` to track `gomod` and `github-actions` updates.
- **Per-Tenant Deploy Concurrency Lock**: Added `tenantLocks` in the control-plane daemon to serialize concurrent deployments per tenant while allowing deploys across different tenants to proceed independently.
- **Trusted Proxy `ClientIP` Rate Limiting**: Added `SMALLCLOUD_TRUSTED_PROXIES` support so `ClientIP` honors `X-Forwarded-For` / `X-Real-IP` headers only from configured trusted proxy IPs or CIDRs when enforcing `RateLimitMiddleware`.
- **Interactive Operator Web UI Actions**: Added interactive controls in the Operator Web UI for triggering `/v1/rollback`, `/v1/canary/reconcile`, and `/v1/prune`.
- **CI Vulnerability Scanning**: Added `govulncheck` (`go run golang.org/x/vuln/cmd/govulncheck@latest ./...`) to `.github/workflows/ci.yml`.
- **Graceful Shutdown WAL Flush**: Added `Daemon.SyncAllWAL()` to flush SQLite WAL state across tenants during graceful `ServeWithContext` shutdown.
- **Audit Event Type Filtering**: Added `AuditLog.ListFiltered` and `GET /v1/events?type=...` filtering for querying audit events by type.
- **Strict Content-Security-Policy Headers**: Added strict `Content-Security-Policy` headers in `SecurityHeadersMiddleware` to harden HTTP and Embedded Operator Web UI responses.
- **Operator Web UI Accessibility & Filtering**: Updated `daemon/ui.go` with WCAG 2.1 AA accessibility improvements, `:focus-visible` focus rings, ARIA live regions, responsive table wrappers, and an audit event-type filter.
- **OpenAPI 3.1.0 Specification**: Added `docs/openapi.yaml` documenting the SmallCloud control-plane HTTP API.
- **End-to-End HTTP Integration Suite**: Added `cli/e2e_test.go` covering full-product end-to-end HTTP integration workflows.
- **Operator UI KPI Cards & Worker Nodes View**: Added summary KPI cards and a Worker Nodes panel to the embedded Operator Web UI (`daemon/ui.go`).
- **Control-Plane Load Tests**: Added `daemon/load_test.go` exercising concurrent control-plane workloads.
- **Environment Template & Repository Governance**: Added `.env.example`, `.github/CODEOWNERS`, and `.github/dependabot.yml`.
- **ADR-002 & Production Deployment Runbook**: Added `docs/adr/002-control-plane-hardening-and-dr.md` and `docs/DEPLOYMENT.md`.
- **`RenderCaddyfile` Allocation Optimization**: Reduced string allocations in `daemon.RenderCaddyfile` when rendering Caddyfile route blocks.
- **Form Content-Type Rejection Middleware**: Added `RejectFormContentTypeMiddleware` to reject form-encoded requests with HTTP `415 Unsupported Media Type` on JSON API endpoints.
- **Local Production-Style Compose Stack**: Added `docker-compose.yml` (`smallcloud` daemon with `/healthz` healthcheck and `smallcloud_state` volume + `caddy:2-alpine` reverse proxy) and `Caddyfile.example` routing `control.smallcloud.local` with `encode zstd gzip` and security headers.

## [v0.2.0] - 2026-11-26

### Hardening, Observability & Disaster Recovery
- **HTTP Security Middleware**: Added token-bucket `RateLimitMiddleware`, `X-Request-ID` propagation, and HTTP security headers (`X-Content-Type-Options`, `X-Frame-Options`, `Referrer-Policy`, `Cache-Control`).
- **Readiness Endpoint**: Added `GET /readyz` to verify daemon readiness separately from `/healthz`.
- **Worker Pool Persistence**: Persisted `WorkerPool` node state across daemon restarts.
- **Disaster Recovery Backup Bundles**: Added `ExportBackupBundle`, `VerifyBackupBundle`, and `RestoreBackupBundle` in `daemon/backup.go` for portable `.tar.gz` app and SQLite replica archives with SHA-256 verification.
- **Unsafe Linker `[env]` Blocking**: Blocked unsafe dynamic linker environment variables (e.g. `LD_PRELOAD`, `LD_LIBRARY_PATH`, `DYLD_*`) in `smallcloud.toml` `[env]` validation.
- **Backup & Snapshot CLI Commands**: Added `smallcloud verify-snapshot`, `smallcloud backup`, and `smallcloud restore-bundle` CLI subcommands.
- **Structured Access Logging**: Added structured `log/slog` HTTP access logging in the control-plane daemon, controlled via `SMALLCLOUD_ACCESS_LOG` (default `true`).
- **Backup Download Endpoint & Client**: Added `GET /v1/backup` on the control-plane daemon and `DaemonClient.DownloadBackup` in the CLI client.
- **Archive Extraction Hardening**: Hardened `.tar.gz` backup extraction against tar-bomb path traversal, oversized entries, and unsafe symlinks/hardlinks.
- **CLI Version & Build Metadata**: Added `smallcloud version` subcommand with `cli.Version` ldflags injection in CI builds.
- **CI Coverage Reporting**: Updated GitHub Actions CI to collect Go test coverage with `go test -race -coverprofile=coverage.out ./...` and report total coverage.
- **Remote Restore Endpoint & Client**: Added `POST /v1/restore` on the control-plane daemon, `DaemonClient.RestoreBackup` in the CLI client, and remote `smallcloud restore-bundle` support when `SMALLCLOUD_DAEMON_URL` is configured.
- **Canary Reconciliation Endpoint & CLI**: Added `POST /v1/canary/reconcile`, `DaemonClient.ReconcileCanary`, and the `smallcloud canary-reconcile` CLI command for automated canary health evaluation and reconciliation.
- **State Durability & Fallback Recovery**: Added `state.json.bak` backup and `.sha256` checksum verification with automatic fallback recovery when loading persisted daemon state.
- **Docker Container Resource & Label Flags**: Enforced container limits and metadata via Docker `--memory`, `--cpus`, and `--label` flags in `daemon/runtime.go`.
- **Cross-Platform Release Workflow**: Added `.github/workflows/release.yml` to test, run `smallcloud eval`, and publish `linux`/`darwin` (`amd64`/`arm64`) binaries with `checksums.txt` on `v*` tags.
- **Threat Model & Security Policy**: Expanded `docs/THREAT_MODEL.md` with STRIDE threat analysis and added `SECURITY.md` with vulnerability disclosure and hardening guidance.
- **Webhook Retry Backoff**: Added bounded exponential backoff retries to `WebhookNotifier` for transient webhook delivery failures.
- **Worker Node Lifecycle Endpoints & Client**: Added `DELETE /v1/nodes` and `GET /v1/nodes/select` on the control-plane daemon alongside `DaemonClient.RemoveNode`, `DaemonClient.HeartbeatNode`, and `DaemonClient.SelectNode` in the CLI client.
- **Docker Container Privilege Hardening**: Enforced `--security-opt no-new-privileges:true` and `--cap-drop ALL` when launching containers in `daemon/runtime.go`.
- **Daemon Microbenchmarks**: Added `daemon/bench_test.go` microbenchmarks for core control-plane paths.
- **Stale Worker-Node Reaping**: Added `SMALLCLOUD_WORKER_TTL` stale worker-node reaping in `ServeWithContext` (default `5m`).
- **Cgroup & Config Fuzz Tests**: Added `daemon/cgroup_test.go` and `FuzzConfigParse` in `pkg/config/fuzz_test.go`.

### Wave 7 — Distributed Edge, Zero-Trust Mesh & Developer Platform
- **GitHub Webhook Git-Push Deployments**: HMAC-SHA256 webhook signature verification (`VerifyGitHubSignature`) and push event parsing (`ParseGitHubPushEvent`) in `daemon/gitops.go`.
- **Interactive App Scaffolding & Plugin Templates**: Expanded `smallcloud init` template scaffolding across FastAPI, Node.js, and Go runtimes.
- **Automated Chaos & Canary Auto-Rollback**: Automated canary health evaluation and rollback in `daemon/canary_auto.go`.
- **Multi-Region SQLite Read Replicas**: Read-only edge replica WAL streaming support.
- **WireGuard Mesh Control-Plane Tunneling**: Encrypted peer-to-peer mesh tunneling between control-plane daemon and worker nodes.

### Wave 6 — Enterprise Control Plane, Multi-Tenant Quotas & Release Lifecycle
- **Org-Level Aggregate Spend Quotas**: Soft and hard monthly spend rollups across applications per `org_id`.
- **Release Artifact Signing & Checksum Attestation**: Release artifact signing and checksum verification in `pkg/core/attestation.go`.
- **Streaming Container Logs**: `smallcloud logs` CLI command and `/v1/logs` daemon endpoint.
- **Canary Traffic Weighting**: Weighted traffic splitting (`X%` Blue / `Y%` Green) via `smallcloud canary` and `/v1/canary`.
- **Multi-Node Worker Pool & Edge Route Sync**: Multi-host scheduling and edge proxy route synchronization.

### Wave 5 — Full Product Engineering & Scope Expansion
- **Embedded Operator Web UI**: Single-binary dashboard served at `/` and `/ui` for inspecting app health, budget burn, and deployments.
- **Signed Budget/Alert Webhooks**: HMAC-SHA256 signed webhook deliveries on `alert_at_pct` and `hard_stop` events.
- **Live `doctor --live` TLS & Caddy Admin Probe**: Active Caddy Admin API and daemon readiness verification.
- **Automated Snapshot Pruning**: Retention-based local WAL snapshot pruning via `smallcloud prune` and `/v1/prune`.

### Wave 4 — Production Control Plane & Multi-Runtime Maturity
- **Audit Log & Event Stream**: Append-only structured audit log and `GET /v1/events` endpoint.
- **App Teardown (`destroy`)**: `smallcloud destroy` with Caddy route removal, container stop, and optional data purge.
- **`[env]` Config & Runtime Injection**: `smallcloud.toml` `[env]` table passed into the container runtime.
- **Go SQLite Template**: Zero-dependency Go starter in `templates/go-sqlite/`.
- **HTTP Readiness Gate & Prometheus `/metrics`**: Readiness probing (`pkg/core/health.go`) and Prometheus metrics endpoint.

### Wave 3 — Launch & Design Partner Validation
- Published reproducible `smallcloud eval` benchmark results in `README.md`.
- Added Node.js 22 ESM starter in `templates/node-sqlite/`.

### Wave 2 — MVP & Eval Gate
- Authored `docs/adr/001-small-software-architecture.md` and `docs/THREAT_MODEL.md`.
- Implemented core control-plane pipeline, deterministic unit tests, `smallcloud eval`, and GitHub Actions CI.

### Wave 1 — Initial Setup
- Initialized `cli/`, `daemon/`, `pkg/config/`, and `templates/fastapi-sqlite/`.
- Implemented `smallcloud.toml` parser with `max_monthly_usd` budget cap, cgroups v2 writer, Litestream WAL sync, and Caddy Blue/Green route swapping.
