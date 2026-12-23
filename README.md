> **Open tool** — working open-source software with published releases, not a company.
> From the same practice as the instruments: [`keelway-verify`](https://github.com/creova-gif/keelway/tree/main/pkgs/keelway-evidence) · [`attestline`](https://github.com/creova-gif/attestline)

# SmallCloud

[![CI](https://github.com/creova-gif/smallcloud/actions/workflows/ci.yml/badge.svg)](https://github.com/creova-gif/smallcloud/actions/workflows/ci.yml)
[![Go 1.26](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

SmallCloud deploys single-node and edge-routed web applications from a repository to HTTPS. It enforces Linux cgroups v2 limits, replicates SQLite with Litestream, swaps Blue/Green and canary routes through Caddy, and stops traffic when an application reaches `max_monthly_usd`.

## Architecture

```mermaid
flowchart LR
    CLI["smallcloud CLI"] -->|HTTP / Local State| Daemon["Control Plane Daemon (smallcloud serve)"]
    CLI -->|--cloud / account token| CP["Hosted Control Plane (smallcloud-cp)"]
    CP <-->|long-poll tunnel / scoped relay| Daemon
    Agents["Agent clients"] -->|stdio| MCP["smallcloud mcp"]
    MCP -->|DaemonClient → /v1| Daemon
    Agents -->|POST /mcp| Daemon
    Daemon --> Runtime["Docker / OCI Runtime & cgroups v2"]
    Daemon --> Caddy["Caddy Reverse Proxy (Blue/Green & Canary)"]
    Daemon --> Litestream["Litestream SQLite WAL Replication"]
    Daemon --> Breaker["Budget Circuit Breaker & Org Quotas"]
    Daemon --> UI["Operator Web UI (/ui) & /metrics"]
```

## Key Features

- **Blue/Green & Canary Swaps**: Atomic Caddy upstream switching, weighted canary traffic splitting (`X%` Blue / `Y%` Green), automated canary rollback, and instant `rollback` to previous releases.
- **Hard Monthly Budget Caps & Org Quotas**: Synchronous spend circuit breaker (`ErrBudgetExceeded` / HTTP `402` with `Retry-After`), per-app `max_monthly_usd` limits, automated monthly billing-cycle rollovers, and org-level aggregate quotas.
- **Streaming SQLite WAL Replication & Snapshot Pruning**: Bounded-buffer `io.Copy` + `io.TeeReader` WAL streaming with SHA-256 verification, atomic `os.Rename` restores, and automated retention-based snapshot pruning.
- **Durable Control-Plane State**: Atomic `state.json` persistence with `.bak` fallback recovery and `.sha256` checksum verification across daemon restarts.
- **Multi-Runtime Starter Templates**: Production-ready templates for FastAPI (`templates/fastapi-sqlite/`), Node.js 22 ESM (`templates/node-sqlite/`), and Go (`templates/go-sqlite/`).
- **Zero-Config Deploys**: With `app.runtime = "auto"` (the default) or an explicit `go`/`node`/`python`, the daemon detects the source tree's runtime and generates a `Dockerfile` when the tree has none; an existing `Dockerfile` always wins.
- **Operator Web UI & Prometheus `/metrics`**: Embedded single-binary dashboard at `/` and `/ui` for inspecting app health, budget burn, and recent deployments, plus Prometheus metrics and `/healthz`.
- **HMAC Webhooks & GitOps**: HMAC-SHA256 signed budget/alert webhook deliveries (`X-SmallCloud-Signature-256`) and GitHub push webhook verification for GitOps deployments.

## Installation

Prebuilt release binaries for `linux` and `darwin` (`amd64` and `arm64`) with SHA-256 `checksums.txt` are published on GitHub Releases for `v*` tags.

Install with Go 1.26+:

```bash
go install github.com/creova-gif/smallcloud/cli/cmd/smallcloud@latest
```

Or build from source:

```bash
git clone https://github.com/creova-gif/smallcloud.git
cd smallcloud
go build -o smallcloud ./cli/cmd/smallcloud
```

## Quickstart

1. Browse the template gallery and scaffold a new application (`fastapi`, `node`, or `go` — aliases also accept the full names `fastapi-sqlite`, `node-sqlite`, `go-sqlite`):

```bash
smallcloud templates                 # list the gallery
smallcloud init --template fastapi ./my-app   # scaffolds source + smallcloud.toml
```

2. Run preflight checks:

```bash
smallcloud doctor --live ./my-app
```

3. Start the control-plane daemon (optional, for HTTP mode and the Operator Web UI):

```bash
smallcloud serve --addr 127.0.0.1:7420
```

4. Deploy and verify status:

```bash
smallcloud deploy ./my-app v1.0.0
smallcloud status ./my-app
```

### Docker Compose Quickstart

Run a local production-style stack (`smallcloud` control-plane daemon + `caddy` reverse proxy) with persistent state:

```bash
cp .env.example .env
docker compose up -d
```

- **Control-plane daemon**: `http://127.0.0.1:7420` (health check at `/healthz`, persistent state in the `smallcloud_state` named volume at `/var/lib/smallcloud`).
- **Caddy reverse proxy**: Routes `control.smallcloud.local` on ports `80`/`443` to `smallcloud:7420` using [Caddyfile.example](Caddyfile.example) with `zstd`/`gzip` compression and security headers.

## CLI Command Reference

| Command | Description | Example |
| :--- | :--- | :--- |
| `init` | Scaffold a starter app — copies the embedded template's source files plus a personalized `smallcloud.toml` (`fastapi`, `node`, or `go`; full names like `go-sqlite` also work) | `smallcloud init --template fastapi ./my-app` |
| `templates` | List the starter-template gallery | `smallcloud templates` |
| `doctor` | Run local or live (`--live`) preflight checks | `smallcloud doctor --live ./templates/fastapi-sqlite` |
| `package` | Build bundle manifest (`Dockerfile`, `Caddyfile`, `litestream.yml`) | `smallcloud package ./templates/fastapi-sqlite` |
| `deploy` | Deploy an application release with cgroups, storage, and Blue/Green swap. `--preview` deploys a TTL-bound preview; `--cloud` routes through a linked `smallcloud-cp` | `smallcloud deploy ./templates/fastapi-sqlite v1.0.0` |
| `previews` / `preview-delete` | List or delete preview environments for an app | `smallcloud previews ./my-app` |
| `bind` / `unbind` / `bindings` | Bind a GitHub repo to an app for push/PR webhook deploys, or inspect bindings | `smallcloud bind acme/my-app ./my-app main` |
| `alerts` / `alert-add` / `alert-del` | Manage persisted alert rules (metric/op/threshold/severity) with live firing state | `smallcloud alert-add ./my-app budget_spend_usd gte 50 api critical` |
| `alert-channel` / `alert-channel-set` / `alert-channel-del` | Manage the org's signed alert webhook endpoint | `smallcloud alert-channel-set ./my-app https://hooks.example.com/sc secret` |
| `drill` | Run a replica restore drill and record an RPO receipt | `smallcloud drill ./my-app` |
| `restore` | Roll the app's SQLite file back to the latest verified replica and restart | `smallcloud restore ./my-app` |
| `token` | Mint, list, and revoke org/app-scoped `sc_*` API tokens | `smallcloud token create ci acme` |
| `cloud` | Link this daemon to a `smallcloud-cp` control plane (`link`/`unlink`/`status`) | `smallcloud cloud link http://cp:9100 <code>` |
| `mcp` | Run the MCP agent server over stdio; the same tool surface is also mounted at `POST /mcp` on a serving daemon | `SMALLCLOUD_DAEMON_URL=… smallcloud mcp` |
| `manifest` | Print the agent capability registry (JSON: CLI command ↔ `/v1` route ↔ MCP tool) | `smallcloud manifest` |
| `rollback` | Roll back an application to its previous active release | `smallcloud rollback ./templates/fastapi-sqlite` |
| `promote` | Promote the standby release to active at 100% (same blue/green swap as rollback, promote-framed) | `smallcloud promote ./templates/fastapi-sqlite` |
| `releases` | Show per-release traffic split, canary weight, and release history | `smallcloud releases ./templates/fastapi-sqlite` |
| `env` | Manage app env vars — `env [dir]` lists names (masked), `env set [dir] K=V...`, `env unset [dir] K...`, `env reveal [dir] [K...]` prints values via the audited reveal path | `smallcloud env set ./my-app API_KEY=…` |
| `canary` | Shift a percentage of traffic to the canary upstream | `smallcloud canary ./templates/fastapi-sqlite 20` |
| `canary-reconcile` | Evaluate canary health and promote or roll back automatically | `smallcloud canary-reconcile ./templates/fastapi-sqlite` |
| `status` | Inspect current release, route color, cgroups, and budget state | `smallcloud status ./templates/fastapi-sqlite` |
| `list` / `ps` | List all deployed applications managed by the control plane | `smallcloud list` |
| `logs` | Fetch container logs (`--errors` filters); `-f`/`--follow` streams new lines like `tail -f` | `smallcloud logs -f ./templates/fastapi-sqlite` |
| `events` | Query the append-only control-plane audit event stream | `smallcloud events` |
| `budget` | View or update an application's `max_monthly_usd` cap | `smallcloud budget set ./templates/fastapi-sqlite 10.00` |
| `org-quota` | Set or inspect organization-level aggregate monthly spend quotas | `smallcloud org-quota set acme 100.00` |
| `meter` | Record metered spend against an application's monthly budget | `smallcloud meter ./templates/fastapi-sqlite 1.25` |
| `rollover` | Trigger monthly billing-cycle budget rollover | `smallcloud rollover` |
| `prune` | Prune historical local WAL snapshots keeping the latest N | `smallcloud prune ./templates/fastapi-sqlite 5` |
| `verify-snapshot` | Verify the integrity and SHA-256 checksum of the latest local WAL snapshot | `smallcloud verify-snapshot ./templates/fastapi-sqlite` |
| `backup` | Export an application's state and SQLite replica into a `.tar.gz` backup bundle | `smallcloud backup ./templates/fastapi-sqlite ./backup.tar.gz` |
| `restore-bundle` | Restore an application's state and SQLite replica from a `.tar.gz` backup bundle | `smallcloud restore-bundle ./backup.tar.gz` |
| `export` | Export an org's full offboarding bundle — audit history, snapshots, app configs, and repo bindings — into one `.tar.gz` | `smallcloud export acme ./acme-export.tar.gz` |
| `destroy` | Tear down an application, remove Caddy routes, and stop containers | `smallcloud destroy ./templates/fastapi-sqlite` |
| `nodes` | Manage multi-node worker pool registration and edge routing status | `smallcloud nodes` |
| `serve` | Start the HTTP control-plane daemon, API, `/metrics`, and Web UI | `smallcloud serve --addr 127.0.0.1:7420` |
| `open` | Open the app's `https://<domain>` in a browser (`--print` outputs the URL only) | `smallcloud open ./templates/fastapi-sqlite` |
| `costs` | Summarize metered spend per app and per org (estimate, not billing) | `smallcloud costs` |
| `config` | `lint` validates `smallcloud.toml`; `schema` prints the JSON Schema for editor wiring | `smallcloud config lint .` |
| `completion` | Print a shell completion script for bash, zsh, or fish | `smallcloud completion zsh` |
| `eval` | Run the deterministic control-plane evaluation suite | `smallcloud eval` |
| `version` | Print the `smallcloud` CLI version | `smallcloud version` |

## Configuration (`smallcloud.toml`)

```toml
[app]
name = "fastapi-starter"
org_id = "org-indie-default"
domain = "starter.smallcloud.dev"
port = 8000
healthcheck = "/healthz"
runtime = "dockerfile"

[resources]
cpu_millicores = 500
memory_mb = 256

[budget]
max_monthly_usd = 5.00
alert_at_pct = 80.0
hard_stop = true

[storage]
sqlite_path = "/data/app.db"
replica_url = "gs://smallcloud-replicas/org-indie-default/fastapi-starter"
sync_ms = 1000

[env]
LOG_LEVEL = "info"
```

### Sections

- **`[app]`**: `name`, `org_id`, `domain`, `port` (default `8000`), `healthcheck` (default `/healthz`), `runtime` (default `auto`; one of `auto`, `dockerfile`, `go`, `node`, `python`).
- **`[resources]`**: `cpu_millicores` (default `500`), `memory_mb` (default `256`).
- **`[budget]`**: `max_monthly_usd`, `alert_at_pct` (default `80.0`), `hard_stop` (default `true`).
- **`[storage]`**: `sqlite_path` (default `/data/app.db`), `replica_url`, `sync_ms` (default `1000`).
- **`[env]`**: Key-value pairs injected securely into the container runtime. Env vars can also be managed at runtime: `PUT /v1/apps/{org}/{app}/env` merges keys and `DELETE` unsets them (containers restart to apply), `POST .../env/reveal` returns values to the org's authenticated caller (audited as `env_revealed`, key names only). Values are sealed at rest in `state.json` when `SMALLCLOUD_STATE_KEY` is set.

## Hosted Control Plane (`smallcloud-cp`)

An optional second binary turns a fleet of `smallcloud serve` daemons into a multi-tenant PaaS: accounts, orgs, Stripe-gated deployments, metering, a web console, and a long-poll tunnel that reaches daemons behind NAT (daemons dial out — no inbound exposure).

```bash
smallcloud-cp   # envs below; serves :9100 by default, console at /console
# on each daemon host:
smallcloud cloud link http://cp:9100 <one-time code from POST /v1/links>
smallcloud serve --addr 127.0.0.1:7420   # tunnel auto-starts when linked
# from any client:
SMALLCLOUD_CP_URL=http://cp:9100 SMALLCLOUD_CP_TOKEN=sc_acct_... \
  smallcloud deploy --cloud ./my-app v1.0.0
```

CP env vars: `SMALLCLOUD_CP_ADDR` (listen), `SMALLCLOUD_CP_STATE` (state file path), `SMALLCLOUD_CP_STORE` (`json` default, `sqlite[:path]`, or `postgres://dsn` — see [ADR-013](docs/adr/013-cp-state-backend.md)), `SMALLCLOUD_HOSTED_COMPUTE=true` (lifts the THREAT_MODEL §4.2 hosted-compute gate), `STRIPE_SECRET_KEY` + `STRIPE_PRICE_ID` + `SMALLCLOUD_STRIPE_WEBHOOK_SECRET` + `SMALLCLOUD_CP_PUBLIC_URL` (billing), `SMALLCLOUD_TLS_CERT`/`SMALLCLOUD_TLS_KEY`. Managed replica buckets are off unless the operator configures a real object-storage backend: `SMALLCLOUD_S3_BUCKET` + `SMALLCLOUD_S3_ACCESS_KEY` + `SMALLCLOUD_S3_SECRET_KEY` (optional `SMALLCLOUD_S3_REGION`, `SMALLCLOUD_S3_ENDPOINT` for S3-compatible stores) — unset, bucket provisioning answers 404 and daemons keep their own `replica_url`. Full design: [docs/designs/hosted-control-plane.md](docs/designs/hosted-control-plane.md) and [ADR-010](docs/adr/010-hosted-control-plane.md).

## Environment Variables

| Variable | Description |
| :--- | :--- |
| `SMALLCLOUD_DAEMON_URL` | Base URL of a running `smallcloud serve` daemon (e.g., `http://127.0.0.1:7420`) so CLI commands talk to the daemon over HTTP instead of local state files. |
| `SMALLCLOUD_API_TOKEN` | Require auth on all HTTP endpoints when set (`/healthz`, `/readyz`, the HMAC-verified `/webhooks/github`, and the share-token `/v1/gate/*` forward-auth check stay open). `smallcloud serve` generates a token for loopback binds when unset and refuses non-loopback binds without one. Accepts `Authorization: Bearer <token>` or HTTP Basic auth with the token as the password — the browser prompt covers the Web UI, and Prometheus can scrape `/metrics` via `basic_auth`. The CLI attaches the token when `SMALLCLOUD_DAEMON_URL` is set. |
| `SMALLCLOUD_CADDY_ADMIN_URL` | Caddy Admin API URL used when syncing live Blue/Green routes. |
| `SMALLCLOUD_RUNTIME` | Container runtime for `smallcloud serve` (`docker` enables real containers; unset deploys to the noop runtime — routes register but nothing runs). |
| `SMALLCLOUD_WEBHOOK_URL` | Target HTTP endpoint for signed budget/alert webhook deliveries. |
| `SMALLCLOUD_WEBHOOK_SECRET` | HMAC-SHA256 signing secret for `X-SmallCloud-Signature-256` webhook headers. |
| `SMALLCLOUD_HEALTH_PROBE_TIMEOUT` | Timeout duration for HTTP readiness probes (e.g., `2s`). |
| `SMALLCLOUD_ROLLOVER_INTERVAL` | Background interval for automated monthly billing-cycle rollover checks (e.g., `1h`). |
| `SMALLCLOUD_RATE_LIMIT` | Maximum HTTP API requests per minute allowed by `RateLimitMiddleware` (default `600`, e.g., `20`). |
| `SMALLCLOUD_TRUSTED_PROXIES` | Comma-separated trusted proxy IPs or CIDRs used by `ClientIP` to honor `X-Forwarded-For` / `X-Real-IP` headers for `RateLimitMiddleware`. |
| `SMALLCLOUD_ACCESS_LOG` | Log structured JSON HTTP access records to stderr (default `true`). |
| `SMALLCLOUD_WORKER_TTL` | Stale worker-node reaper TTL in `smallcloud serve` (default `5m`). |
| `SMALLCLOUD_MAX_INFLIGHT` | Maximum concurrent in-flight HTTP requests before `503` load shedding (default `256`). |
| `SMALLCLOUD_TLS_CERT` / `SMALLCLOUD_TLS_KEY` | TLS certificate/key pair for `smallcloud serve` and `smallcloud-cp`; both required to enable HTTPS. |
| `SMALLCLOUD_STATE_KEY` | Passphrase that seals every app's env vars at rest in `state.json` (AES-256-GCM). Recommended for any install handling real secrets; required to load a state file that already contains sealed values. |
| `SMALLCLOUD_EGRESS` | Set to `edgegate` to inject EdgeGate egress env vars (`SMALLCLOUD_EGRESS_URL`, `SMALLCLOUD_EGRESS_TOKEN`, `SMALLCLOUD_EGRESS_AUTH_HEADER`, `SMALLCLOUD_EGRESS_ORG`, `SMALLCLOUD_EGRESS_WORKLOAD`) into every container at start. Apps call `{SMALLCLOUD_EGRESS_URL}/o/{SMALLCLOUD_EGRESS_ORG}/a/{SMALLCLOUD_EGRESS_WORKLOAD}/<route>` with `X-EdgeGate-Token`; upstream secrets stay in EdgeGate. User-set `SMALLCLOUD_EGRESS_*` keys win (per-app opt-out). Requires `SMALLCLOUD_EGRESS_ADDR` + `SMALLCLOUD_EGRESS_TOKEN`; serve refuses to start without them. Runtime-only — never written to `state.json`. |
| `SMALLCLOUD_CADDY_ACCESS_LOG_DIR` | Per-site Caddy JSON access-log directory; enables request/egress usage metering (EXP-G2). |
| `SMALLCLOUD_CP_URL` / `SMALLCLOUD_CP_TOKEN` | Control-plane URL and `sc_acct_*` account token for `deploy --cloud` and `cloud` subcommands. |
| `SMALLCLOUD_GITHUB_WEBHOOK_SECRET` | HMAC-SHA256 secret verifying `X-Hub-Signature-256` on `POST /webhooks/github` (push → deploy, `pull_request` → preview). |
| `SMALLCLOUD_GIT_TOKEN` | GitHub token for private-repo codeload fetches and commit-status posts (`smallcloud/deploy`, `smallcloud/preview` contexts) after GitOps deploys/previews. |
| `SMALLCLOUD_STATE_DIR` | Directory for CLI/daemon local state (`state.json`, cgroups, replicas); defaults to a temp-dir `smallcloud-state` when unset. |
| `SMALLCLOUD_MAX_UPLOAD_BYTES` | Override the source-upload size cap in bytes for `PUT /v1/apps/{org}/{app}/source`. |
| `SMALLCLOUD_PREVIEW_MAX_PER_APP` | Maximum live preview environments per app (default `4`). |
| `SMALLCLOUD_PREVIEW_DRAIN` | Drain window applied when the preview reaper expires a TTL-bound preview (default `5s`). |
| `SMALLCLOUD_ALERT_WEBHOOK_ALLOW_PRIVATE` | Set to `1` to permit alert-channel webhook URLs targeting loopback/private/link-local addresses; by default they are blocked as an SSRF surface. |
| `SMALLCLOUD_METER_INTERVAL` | Usage-metering sample interval as a duration (default `1m`). |
| `SMALLCLOUD_USD_PER_APP_HOUR` / `SMALLCLOUD_USD_PER_MREQ` / `SMALLCLOUD_USD_PER_GB` | Override the metering rate card; defaults derive from the $5/app-month price (~$0.006944/app-hour, $0.10 per million requests, $0.10/GB). |
| `SMALLCLOUD_LITESTREAM_BIN` | Path to the `litestream` binary used for WAL replication (default: `litestream` on `PATH`). |
### Private apps & share links

Set `visibility: private` on an app (`PUT /v1/apps/{org}/{app}/visibility`) and
Caddy gates every request through the daemon's share-token check
(`forward_auth` → `/v1/gate`). Owners mint revocable `sc_share_*` tokens with
`POST /v1/apps/{org}/{app}/shares` (returned once, stored as sha256) and hand
colleagues a `https://<app-domain>/?key=<token>` link — the gate redeems it to
an `sc_key` cookie on first hit. `DELETE /v1/apps/{org}/{app}/shares` revokes.


## Benchmark Results

Generate the release binary and run 7 iterations of `smallcloud eval`:

```bash
go build -o /tmp/smallcloud-bin ./cli/cmd/smallcloud
for i in 1 2 3 4 5 6 7; do /tmp/smallcloud-bin eval; done
```

| Metric | Target | Measured (7 runs, release binary) | Limiter |
| :--- | :--- | :--- | :--- |
| Deploy control-plane swap | `< 30,000 ms` | `0 ms` median (`0` to `2 ms` range) | Local filesystem `cpu.max` and `memory.max` writes |
| Route swap and rollback | `< 300 ms` | `0 ms` median (`0` to `8 ms` range) | Mutex acquisition and map update in `CaddyRouter` |
| Spend cap stop (`max_monthly_usd`) | `100%` | `100%` (`100/100` calls rejected with `ErrBudgetExceeded`) | Synchronous check in `BudgetTracker.CheckAllowed` |
| SQLite restart data loss | `0 bytes` | `0 bytes` (`55/55` bytes and SHA-256 verified) | Temp-file write and atomic `os.Rename` |

## Repository Layout

- `cli/`: CLI commands, HTTP `DaemonClient`, `doctor` preflight checks, and entrypoints `cli/cmd/smallcloud/main.go` (`smallcloud`) and `cli/cmd/smallcloud-cp/main.go` (`smallcloud-cp`).
- `daemon/`: Control-plane HTTP server, cgroups v2 writer, `StorageManager`, `CaddyRouter`, `BudgetTracker`, audit log, webhooks, GitOps, canary auto-rollback, alert rules/channels, preview environments, usage metering, env sealing, and Operator Web UI.
- `agent/`: Agent-native deploy surface — the capability registry (`registry.go`) plus the MCP server (`smallcloud mcp` stdio and `POST /mcp` streamable HTTP) whose tools map 1:1 to CLI commands and `/v1` routes.
- `cp/`: `smallcloud-cp` hosted control plane — accounts/orgs/members, daemon links and tunnels, Stripe billing, the operator console, and a pluggable JSON/SQLite state backend.
- `pkg/config/`: `smallcloud.toml` parser and validator (`org_id` tenant scoping, `max_monthly_usd`, `[env]`).
- `pkg/core/`: Release artifact attestation and HTTP readiness health probing.
- `pkg/detect/`: Zero-config runtime detection and Dockerfile rendering for source trees without a `Dockerfile` (EXP-C).
- `templates/`: Embedded starter-template catalog (`templates.go`) powering `smallcloud templates` and `init`.
- `templates/fastapi-sqlite/`: Python 3.12 FastAPI + SQLite starter (`Dockerfile`, `Caddyfile`, `litestream.yml`, `smallcloud.toml`).
- `templates/node-sqlite/`: Zero-dependency Node.js 22 ESM HTTP starter (`Dockerfile`, `smallcloud.toml`, `server.mjs`, `test_server.mjs`).
- `templates/go-sqlite/`: Zero-dependency Go starter (`Dockerfile`, `smallcloud.toml`, `main.go`, `main_test.go`).
- `docs/`: Architecture Decision Records, Threat Model, and design documents.
- `brand/`: Brand identity and design-system deliverables — strategy/UX docs, design tokens, and SVG/PNG/favicon assets mapped to the Paper design file.
- `scripts/e2e-smoke/`: Binary-level smoke — spins up real `smallcloud-cp` + `smallcloud serve` processes over TCP and drives account → link → tunnel → `deploy --cloud` → signed GitHub webhook → `/mcp`. Run `go run ./scripts/e2e-smoke` from the repo root.

## Documentation

- [ADR-001: SmallCloud Architecture Decision Record](docs/adr/001-small-software-architecture.md)
- [ADR-002: Control-Plane Hardening, State Durability, and Disaster Recovery](docs/adr/002-control-plane-hardening-and-dr.md)
- [ADR-003: Brand Identity & Design System Direction](docs/adr/003-brand-identity.md)
- [ADR-004: Auth-Gate UI, Metrics, and All Non-Public Routes](docs/adr/004-auth-gate-ui-and-metrics.md)
- [ADR-005: Canary Release Policy](docs/adr/005-canary-policy.md)
- [ADR-006: Spend Metering Scope](docs/adr/006-metering-scope.md)
- [ADR-007: No Billing Surface in v1](docs/adr/007-no-billing-in-v1.md)
- [ADR-008: Single-Node Is v1 Truth](docs/adr/008-single-node-truth.md)
- [ADR-009: Operational Defaults — Halt, Roles, Previews, Retention](docs/adr/009-operational-defaults.md)
- [ADR-010: Hosted Control Plane — Tunnel Transport and Trust Model](docs/adr/010-hosted-control-plane.md)
- [ADR-011: Daemon↔CP State Synchronization](docs/adr/011-state-sync-model.md)
- [ADR-012: Remote MCP Transport — Per-Call Credential Re-Resolution](docs/adr/012-mcp-remote-transport.md)
- [ADR-013: CP State Backend — JSON Default, SQLite Dogfood](docs/adr/013-cp-state-backend.md)
- [Production Deployment Guide & DR Runbook](docs/DEPLOYMENT.md)
- [Security Policy](SECURITY.md)
- [Environment Configuration Template](.env.example)
- [Threat Model](docs/THREAT_MODEL.md)
- [OpenAPI 3.1 Specification](docs/openapi.yaml)
- [Contributing Guide](CONTRIBUTING.md)
- [Changelog](CHANGELOG.md)

## License

Licensed under the [MIT License](LICENSE).
