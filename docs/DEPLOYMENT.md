# Production Linux Deployment Guide & DR Runbook

This guide covers deploying the SmallCloud control-plane daemon (`smallcloud serve`) on a production Linux host behind Caddy with TLS, `systemd` process supervision, preflight verification, and disaster-recovery (DR) backup/restore procedures.

## 1. Binary Installation (`v0.2.0`)

Prebuilt `linux/amd64` and `linux/arm64` binaries with SHA-256 `checksums.txt` are published on GitHub Releases. Download the binary for your architecture and verify its checksum before installing:

```bash
VERSION="v0.2.0"
ARCH="amd64" # or "arm64"

curl -fsSLO "https://github.com/creova-gif/smallcloud/releases/download/${VERSION}/smallcloud-linux-${ARCH}"
curl -fsSLO "https://github.com/creova-gif/smallcloud/releases/download/${VERSION}/checksums.txt"

sha256sum --ignore-missing -c checksums.txt
sudo install -m 0755 "smallcloud-linux-${ARCH}" /usr/local/bin/smallcloud
smallcloud version
```

## 2. Environment & Secret Configuration

Create a dedicated state directory and copy [`.env.example`](../.env.example) to `/etc/smallcloud/smallcloud.env`:

```bash
sudo mkdir -p /etc/smallcloud /var/lib/smallcloud
sudo cp .env.example /etc/smallcloud/smallcloud.env
sudo chmod 0600 /etc/smallcloud/smallcloud.env
```

Generate strong random secrets (for example with `openssl rand -hex 32`) and configure `/etc/smallcloud/smallcloud.env`:

```dotenv
SMALLCLOUD_STATE_DIR=/var/lib/smallcloud
SMALLCLOUD_DAEMON_URL=http://127.0.0.1:7420
SMALLCLOUD_API_TOKEN=<output-of-openssl-rand-hex-32>

SMALLCLOUD_RUNTIME=docker
SMALLCLOUD_CADDY_ADMIN_URL=http://127.0.0.1:2019
SMALLCLOUD_HEALTH_PROBE_TIMEOUT=2s

SMALLCLOUD_ROLLOVER_INTERVAL=1h
SMALLCLOUD_WORKER_TTL=5m

# Scheduled failover drills (opt-in; drills briefly stop app containers)
# SMALLCLOUD_DRILL_INTERVAL=24h

SMALLCLOUD_RATE_LIMIT=600
SMALLCLOUD_TRUSTED_PROXIES=127.0.0.1/32
SMALLCLOUD_ACCESS_LOG=true

SMALLCLOUD_WEBHOOK_URL=https://hooks.example.com/smallcloud/alerts
SMALLCLOUD_WEBHOOK_SECRET=<output-of-openssl-rand-hex-32>
SMALLCLOUD_GITHUB_WEBHOOK_SECRET=<output-of-openssl-rand-hex-32>
```

> Never commit `/etc/smallcloud/smallcloud.env` or `.env` files to version control.

## 3. Caddy TLS Termination

Bind `smallcloud serve` to loopback (`127.0.0.1:7420`) and place Caddy in front of it for automatic HTTPS/TLS termination. Add the following site block to `/etc/caddy/Caddyfile`:

```caddyfile
control.example.com {
    reverse_proxy 127.0.0.1:7420 {
        header_up X-Real-IP {remote_host}
    }
}
```

Reload Caddy after updating the `Caddyfile`:

```bash
sudo systemctl reload caddy
```

Because `SMALLCLOUD_TRUSTED_PROXIES=127.0.0.1/32` is set, `RateLimitMiddleware` honors `X-Forwarded-For` / `X-Real-IP` headers from the local Caddy instance while ignoring spoofed headers from untrusted sources.

## 4. `systemd` Service Unit

Create `/etc/systemd/system/smallcloud.service`:

```ini
[Unit]
Description=SmallCloud Control-Plane Daemon
After=network-online.target docker.service caddy.service
Wants=network-online.target

[Service]
Type=simple
EnvironmentFile=/etc/smallcloud/smallcloud.env
ExecStart=/usr/local/bin/smallcloud serve --addr 127.0.0.1:7420
Restart=on-failure
RestartSec=5s
KillSignal=SIGTERM
TimeoutStopSec=30s
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
```

Enable and start the service:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now smallcloud
sudo systemctl status smallcloud
```

On `SIGTERM`, `smallcloud serve` triggers graceful shutdown (`ServeWithContext`), flushing SQLite WAL state across tenants via `SyncAllWAL()` and persisting `state.json` + `state.json.bak` + `state.json.sha256`.

## 5. Preflight Verification (`smallcloud doctor --live`)

Before deploying workloads, verify the daemon, Docker runtime, cgroups v2, and Caddy Admin API:

```bash
set -a; source /etc/smallcloud/smallcloud.env; set +a
smallcloud doctor --live ./templates/fastapi-sqlite
```

Confirm `"passed": true` in the JSON output and check `/healthz` and `/readyz`:

```bash
curl -fsS http://127.0.0.1:7420/healthz
curl -fsS http://127.0.0.1:7420/readyz
```

When `SMALLCLOUD_API_TOKEN` is set, every route except `/healthz`, `/readyz`, the HMAC-verified `/webhooks/github`, and the share-token `/v1/gate/*` forward-auth check requires credentials. If the variable is unset, `smallcloud serve` generates a token for loopback binds (printed once to stderr) and refuses non-loopback binds without one. Open the operator UI in a browser and enter any username with the API token as the password when prompted, or pass a Bearer header:

```bash
curl -fsS -H "Authorization: Bearer $SMALLCLOUD_API_TOKEN" http://127.0.0.1:7420/metrics
```

For Prometheus, configure `basic_auth` (token as password) or `bearer_token` on the scrape job.

## 6. Disaster Recovery (DR) Runbook

### Verify Latest Local WAL Snapshot

Verify that the latest SQLite replica on disk matches its `.sha256` sidecar:

```bash
smallcloud verify-snapshot ./my-app
```

### Export a Backup Bundle (`backup`)

Export an application's `manifest.json`, `replica.db`, and `replica.db.sha256` into a portable `.tar.gz` archive. When `SMALLCLOUD_DAEMON_URL` and `SMALLCLOUD_API_TOKEN` are set, `backup` downloads the bundle from the running daemon (`GET /v1/backup`) and verifies its integrity locally:

```bash
smallcloud backup ./my-app /var/backups/smallcloud/my-app-$(date -u +%Y%m%dT%H%M%SZ).tar.gz
```

### Restore from a Backup Bundle (`restore-bundle`)

Restore an application's state and SQLite replica from a verified `.tar.gz` bundle. `RestoreBackupBundle` validates archive paths, enforces `io.LimitReader` bounds on metadata/sidecar entries, and verifies SHA-256 checksums before writing to disk. When `SMALLCLOUD_DAEMON_URL` is set, the bundle is uploaded to `POST /v1/restore`:

```bash
smallcloud restore-bundle /var/backups/smallcloud/my-app-20261126T120000Z.tar.gz
```

After restoring, verify the restored snapshot and application status:

```bash
smallcloud verify-snapshot ./my-app
smallcloud status ./my-app
```

### Export an Org Offboarding Bundle (`export`)

Export everything smallcloud holds for one org — the complete audit trail (`audit.jsonl`), repo bindings (`bindings.json`), per-app deploy configs including env (`apps/<app>/app.json`), and each app's snapshot lineage in the same verifiable layout `backup` produces (`apps/<app>/backup/`). This is the data-portability path: a customer can leave with their full operational history in one command. When `SMALLCLOUD_DAEMON_URL` is set the bundle is downloaded from `GET /v1/export?org_id=` and verified locally; scoped `sc_*` tokens may export only their own org.

On the hosted control plane, `smallcloud export` works the same way with `SMALLCLOUD_CP_URL` + `SMALLCLOUD_CP_TOKEN` (account token): `GET /v1/export?org_id=` on the CP relays to the org's linked daemon, which streams the bundle to a single-use upload endpoint rather than through the size-capped tunnel (ADR-015). The CP stages bundles under `SMALLCLOUD_EXPORT_DIR` (default `$TMPDIR/smallcloud-exports`, `0700`), caps uploads at 4 GiB, and deletes each bundle after it is served.

```bash
smallcloud export acme /var/backups/smallcloud/acme-export-$(date -u +%Y%m%dT%H%M%SZ).tar.gz
```

The bundle is a `tar.gz` with `manifest.json` at the root; `VerifyExportBundle` (run automatically after download) checks the manifest, tenant slugs, and that every declared app directory is present.

### Failover Drills (`drill`)

`smallcloud drill ./my-app` stops the app's containers, measures the newest replica's lag against the stop time, restarts, and emits a timestamped RPO receipt. The receipt is persisted on the app (`AppMeta.last_drill`) — visible in `GET /v1/status`, `GET /v1/apps`, and the console's Storage tab — so the measured RPO bound behind the <1s claim is auditable, not a one-off log line. Apps without a replica get `ErrNoReplica`, never a fabricated receipt.

Each receipt is also appended to a bounded per-app history (`AppMeta.drill_history`, newest first, cap 20) exposed as `drill_history` on `AppStatus` — the published receipt log.

**Scheduled drills:** set `SMALLCLOUD_DRILL_INTERVAL` (a Go duration, e.g. `24h`) on the daemon to run the same drill automatically for every app that has a replica. Shadow replicas and replica-less apps are skipped. Drills briefly stop the app's containers, so scheduling is strictly opt-in; a malformed interval fails daemon startup rather than silently disabling the schedule. Scheduled runs are audited with `trigger=scheduled` (manual runs `trigger=manual`), failures emit a `litestream_drill_failed` audit event and increment `smallcloud_drill_failures_total` on `/metrics`.

## 7. Hosted Control Plane (`smallcloud-cp`)

The account/org control plane is a separate binary (`cli/cmd/smallcloud-cp`). It terminates account auth, org links, tunnels to daemons, billing, and the operator console. Deploy it beside — not inside — the workload daemon.

### Environment

```dotenv
SMALLCLOUD_CP_ADDR=0.0.0.0:9100
SMALLCLOUD_CP_STATE=/var/lib/smallcloud-cp/state.json
SMALLCLOUD_CP_STORE=json          # or sqlite[:path] / postgres://user:PASS@host:5432/db?sslmode=require
SMALLCLOUD_CP_PUBLIC_URL=https://cp.example.com
SMALLCLOUD_TLS_CERT=/etc/smallcloud-cp/tls.crt
SMALLCLOUD_TLS_KEY=/etc/smallcloud-cp/tls.key

# Billing (optional until live Stripe ops are configured)
STRIPE_SECRET_KEY=sk_live_...
STRIPE_PRICE_ID=price_...
SMALLCLOUD_STRIPE_WEBHOOK_SECRET=whsec_...

# Required only when the CP itself schedules hosted compute (THREAT_MODEL §4.2)
SMALLCLOUD_HOSTED_COMPUTE=true

# Managed replica buckets (optional). Unset → provisioning is disabled (404)
# and daemons keep their own replica_url. Tenant isolation is the per-org
# path prefix; per-org IAM users are a future STS/IAM integration.
# SMALLCLOUD_S3_BUCKET=smallcloud-replicas
# SMALLCLOUD_S3_REGION=us-east-1
# SMALLCLOUD_S3_ENDPOINT=            # optional S3-compatible endpoint (MinIO, R2, ...)
# SMALLCLOUD_S3_ACCESS_KEY=...
# SMALLCLOUD_S3_SECRET_KEY=...
```

`SMALLCLOUD_CP_STORE` selects the persistence backend ([ADR-013](adr/013-cp-state-backend.md)):

- `json` (default): atomic tmp+rename writes to `SMALLCLOUD_CP_STATE`.
- `sqlite`: WAL-mode SQLite at the same path with `.json`→`.db`; `sqlite:<path>` or `sqlite::memory:` override the location.
- `postgres://…` / `postgresql://…`: Postgres DSN URL (pgx driver). Same `cp_state` snapshot-table semantics inside one transaction per save; use `sslmode=require` (or stronger) off-box. Unknown values fail startup — a typo cannot silently downgrade durability.

Accounts, orgs, daemon links, subscriptions, metering, buckets, and placements persist through either backend; tunnel long-poll waiters and the repo index stay in-memory by design (a CP restart drops in-flight polls — daemons reconnect).

`SMALLCLOUD_CP_ROLE=reader` runs a read replica ([design](designs/cp-read-replicas.md)): GETs serve from an in-memory snapshot refreshed off the versioned backend every `SMALLCLOUD_CP_REFRESH_MS` (default 2000); mutations get `503 CP_READ_ONLY`. Requires `sqlite` or `postgres` — `json` cannot be shared, so reader+json fails startup. Route mutations, `/v1/tunnel/*`, `/v1/relay/*`, and webhooks to the writer at the LB; `/healthz` reports `role` + `state_version` for lag observability.

### Replication & DR

With `sqlite`, point [Litestream](https://litestream.io) at the derived `state.db` — the file is an ordinary SQLite database, so WAL shipping works unmodified. On restore, stop the CP, replace `state.db`, restart. With `json`, back up the `SMALLCLOUD_CP_STATE` file on the same schedule; it is rewritten atomically (tmp+rename) on every mutation.

### systemd unit

```ini
[Unit]
Description=SmallCloud Hosted Control Plane
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
EnvironmentFile=/etc/smallcloud-cp/cp.env
ExecStart=/usr/local/bin/smallcloud-cp
Restart=on-failure
RestartSec=5s
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
```

Verify with `curl -fsS https://cp.example.com/healthz` and the console at `https://cp.example.com/`.

For a full soak environment (CP + workload daemon + edge proxies on one host), see [`deploy/staging/README.md`](../deploy/staging/README.md).
