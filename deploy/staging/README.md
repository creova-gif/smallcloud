# Staging environment runbook

Stands up the full hosted path on one host (Linux, or Docker Desktop with
host networking enabled): the account control plane (`smallcloud-cp`), one
workload daemon, and the edge proxies — enough to soak the tunnel, deploy
pipeline, export path, and (with a second daemon) edge read replicas.

This is **staging, not production**: JSON state backend, `go run`
containers, self-signed CP cert, single replica of everything.

## Zero-DNS design

No public DNS or real certificates are required. Everything uses
`*.localhost` names (resolve to loopback per RFC 6761):

- **CP data path is plaintext loopback HTTP** — `http://localhost:8088`
  (caddy-cp container :80, published as `CP_HTTP_PORT`). The daemon's
  `cloud link` rejects http for non-literal-loopback hostnames, and
  plaintext never leaves the host anyway. Use this URL for
  `SMALLCLOUD_CP_URL`, `bootstrap.sh`, and the CLI.
- `CP_DOMAIN` (default `cp.staging.localhost`) — optional TLS listener
  on `CP_HTTPS_PORT` (8443) with a self-signed cert from
  `gen-certs.sh`, for browser console access without mixed content.
  Browsers warn regardless on `*.localhost` names.
- `APPS_DOMAIN` (default `apps.staging.localhost`) — apps deploy as
  `https://<app>.apps.staging.localhost` served by `caddy-apps` on 443
  with Caddy **internal-CA** certs (browsers will warn; click through).

## Topology

```
                 ┌────────────── host ──────────────┐
  cli/daemon ─8088┤ caddy-cp ──> smallcloud-cp:9100 │
  (loopback HTTP,  │   console, REST, tunnel        │
   data path)      │                                 │
  browser ─8443────┤   (optional TLS listener)       │
  (console, TLS)   │                                 │
                  │                                 │
  app traffic ─443┤ caddy-apps (host net)           │
  (*.localhost)   │   ▲ /load from daemon           │
                  │   │                             │
                  │ smallcloud (daemon, host net)   │
                  │   builds + runs apps; upstreams │
                  │   are 127.0.0.1:<port> on host  │
                  └─────────────────────────────────┘
                            ▲ outbound tunnel poll
                            └── daemon registers via `cloud link`
```

Three things force this shape:

1. **Two Caddies** — the daemon's route-table apply (`POST /load`)
   replaces Caddy's *entire* config, so it cannot share an instance with
   the CP site.
2. **Host networking for `smallcloud` + `caddy-apps`** — app containers
   publish `127.0.0.1:<port>` on the *host*; only a host-network Caddy
   can reach those upstreams. Host-net also puts the Caddy admin API
   (`127.0.0.1:2019`) on the same loopback the daemon uses.
3. **Loopback HTTP for the CP** — Go on macOS ignores `SSL_CERT_FILE`
   (it verifies via Security.framework), so a self-signed CP cert can't
   be trusted by the CLI/daemon there. Plaintext on `localhost` sidesteps
   TLS entirely and is safe because traffic never leaves the host.

## Prerequisites

- Docker + Compose v2 on the host
- `python3`, `curl`, `openssl` on the host (bootstrap + gen-certs)
- Host networking support:
  - Linux: native
  - Docker Desktop: v4.34+ with "host networking" enabled
    (Settings → Resources → Network)
- Ports **80, 443** free on the host (caddy-apps binds them directly),
  **8088** (CP plaintext) and **8443** (CP TLS) free. Note macOS ships
  an `httpd` that owns :80 — `sudo launchctl unload
  /System/Library/LaunchDaemons/org.apache.httpd.plist -w` or use a
  Linux VM/host.

## Bring-up

```sh
cd deploy/staging
cp .env.example .env   # set DAEMON_API_TOKEN (openssl rand -hex 32); defaults are fine otherwise
./gen-certs.sh         # self-signed CP cert (bootstrap also runs this)
docker compose up -d --build   # first build compiles the Go binaries; be patient
./bootstrap.sh
```

`bootstrap.sh` waits for CP health, creates an account, an org
(`compute=linked`), a pairing code, and links the daemon — re-running
mints a *new* account/org each time (check the `cp_state` volume first).

Verify:

```sh
curl -fsS http://localhost:${CP_HTTP_PORT:-8088}/healthz
curl -fsS http://localhost:${CP_HTTP_PORT:-8088}/v1/daemons -H "Authorization: Bearer $ACCOUNT_TOKEN"
docker compose logs smallcloud | grep -i tunnel   # long-poll established
```

## Deploying an app

Deploy with an `https://` site address on the apps domain:

```toml
# smallcloud.toml — domain is a bare RFC-1123 hostname (no scheme)
[app]
name = "hello"
org_id = "<org_id from bootstrap>"
domain = "hello.apps.staging.localhost"
port = 8080
```

then `smallcloud deploy --cloud` with
`SMALLCLOUD_CP_URL=http://localhost:${CP_HTTP_PORT:-8088}` +
`SMALLCLOUD_CP_TOKEN=$ACCOUNT_TOKEN`, or directly against the daemon
(`SMALLCLOUD_DAEMON_URL=http://127.0.0.1:7420` + `SMALLCLOUD_API_TOKEN`).
Traffic: `https://hello.apps.staging.localhost` (internal-CA cert —
browser warns).

## Exercising the moat surfaces

- **Export**: `SMALLCLOUD_CP_URL=http://localhost:8088 SMALLCLOUD_CP_TOKEN=$TOKEN smallcloud export <org_id> out.tar.gz` — exercises the ADR-015 push-upload path end to end (verified live on this stack).
- **Drills/metrics**: `curl http://127.0.0.1:7420/metrics` on the daemon host for `smallcloud_exports_total`, `smallcloud_drills_total`, `smallcloud_drill_failures_total`, replica lag gauges.
- **Console**: `http://localhost:8088/console` (or `https://cp.staging.localhost:8443/console`) — org/daemon/billing views.
- **Stripe rehearsal**: set `STRIPE_SECRET_KEY`/`STRIPE_PRICE_ID`/`SMALLCLOUD_STRIPE_WEBHOOK_SECRET` (test-mode keys) in `.env` before `up`; enables the COMP-02 billing loop without live charges.

### Stripe rehearsal — verified run (2026-12-24, sandbox acct_1UcXZDJkbOdgWtEb)

Webhook-only path verified live (`stripe listen --forward-to localhost:8088/v1/webhooks/stripe` + `SMALLCLOUD_STRIPE_WEBHOOK_SECRET` in `.env`):

1. `customer.subscription.updated` on `sub_…` (metadata `org_id`/`org_name`) → `subs` record in CP state; `GET /v1/subscription?org_id=soak` returns `status=active`.
2. `stripe delete /v1/subscriptions/sub_…` → `customer.subscription.deleted` → status `canceled` → mutating relays fail closed: `POST /v1/apps/soak/soak-app/budget` → **HTTP 402** "org subscription is not active"; `GET` status still 200.
3. `stripe post /v1/subscriptions -d customer=… -d "items[0][price]=price_…" -d "metadata[org_id]=…"` → new sub `active`, webhook re-recorded, gate reopens.
4. `GET /v1/invoice?org_id=soak&month=2026-12` returns metered line items ($0.20 soak-app) + subscription block; `GET /v1/metering` shows the delta ledger.

Follow-up runs (2026-12-27, same sandbox):

5. **`invoice.payment_failed` → `past_due`**: signed webhook payload (org resolved by `subscription` id — invoices carry no org metadata) → `GET /v1/subscription` returns `past_due` → mutating relay `POST /v1/relay/<daemon>/…/restart` → **HTTP 402**; `customer.subscription.updated` → `active` reopens the gate.
6. **Full checkout loop**: `STRIPE_SECRET_KEY` (test-mode `rk_test_`) + `STRIPE_PRICE_ID=price_1Uq1RAJkbOdgWtEbe4jJDbWB` in `.env` → `POST /v1/billing/checkout {"org_id":"rehearsal"}` → real `cs_test_…` Checkout Session → paid with `4242…` card → `customer.subscription.created` webhook → `GET /v1/subscription?org_id=rehearsal` returns `status=active` (`sub_1UrR6vJkbOdgWtEbOfhYfgfb`, `cus_VtDX503eEApJrE`).

Gotcha: `stripe listen --all-thin` forwards **thin events** (id-only payloads) that the webhook rejects with 400 — use `--events customer.subscription.created,customer.subscription.updated,customer.subscription.deleted,invoice.payment_failed,invoice.paid,checkout.session.completed` for snapshot payloads. If the listener is down when checkout completes, Stripe retries deliveries, or any later subscription event re-syncs state.

## P3a soak: second daemon

Edge read replicas need ≥2 linked daemons in one org. Easiest path:
run a second compose project on another host (or VM) pointed at the
same `CP_DOMAIN`, a different `DAEMON_API_TOKEN`, and run `bootstrap.sh`
there with a different `STAGING_DAEMON_LABEL` — but note bootstrap mints
a *new* org each run. To attach daemon-2 to the **same** org, create
the link manually:

```sh
curl -X POST http://localhost:${CP_HTTP_PORT:-8088}/v1/links -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"org_id":"<same org_id>"}'
# then on daemon-2: smallcloud cloud link http://localhost:8088 <code> daemon-2
# (daemon-2 reaches the CP at http://<this-host>:8088 if co-located,
#  or https://<CP_DOMAIN> if remote — http is loopback-only by design)
```

Apps need `storage.replica_url` on a managed bucket (or
`SMALLCLOUD_HOSTED_COMPUTE=true` + S3 env on the CP) for auto-assignment;
see `docs/designs/` edge-replica docs and ADR-014.

## Using a real domain instead

For a production-shaped soak, set `CP_DOMAIN`/`APPS_DOMAIN` to real
hostnames, point DNS at the host, **delete the `:80` plaintext block
from `Caddyfile.cp`** (it would break ACME http-01 and serve cleartext),
delete the `tls` directive's cert paths (let Caddy get a real cert —
it needs ports 80+443), and link daemons with `https://$CP_DOMAIN`.
The loopback-HTTP path exists only to make staging zero-DNS.

## Teardown

```sh
docker compose down          # add -v to wipe cp_state + daemon state + caddy data + certs volume refs
```

## Known staging limitations

- `SMALLCLOUD_CP_STORE=json` — no Litestream/replicas; fine for soak.
- `go run` in containers recompiles on restart; slow but simple. The
  daemon image (`Dockerfile.daemon`) adds `docker-cli` — required for
  builds/runs against the host socket.
- CP data path is plaintext loopback HTTP — safe only because it never
  leaves the host; do not expose `CP_HTTP_PORT` beyond localhost.
- App certs are Caddy internal-CA — browser warnings expected; this is
  not a TLS test.
- Single CP writer — no reader replicas (`SMALLCLOUD_CP_ROLE=reader`
  needs sqlite/postgres).
- Daemon runs `SMALLCLOUD_RUNTIME=docker` against the host socket with
  host networking — workloads are siblings of the daemon container, not
  children, and the daemon shares the host network namespace.
