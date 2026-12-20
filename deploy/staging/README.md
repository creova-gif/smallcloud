# Staging environment runbook

Stands up the full hosted path on one Linux host (or Docker Desktop):
the account control plane (`smallcloud-cp`), one workload daemon, and
the edge proxies — enough to soak the tunnel, deploy pipeline, export
path, and (with a second daemon) edge read replicas.

This is **staging, not production**: JSON state backend, `go run`
containers, HTTP-only app edge, single replica of everything.

## Topology

```
                 ┌────────────── host ──────────────┐
  browser ──443──┤ caddy-cp ──> smallcloud-cp:9100 │
  (console/API)  │   console, REST, tunnel endpoint │
                 │                                  │
  app traffic ──8080─┤ caddy-apps <── /load ── smallcloud (daemon)
                     │   app routes (HTTP-only)      │ builds + runs apps
                     └──────────────────────────────┘
                            ▲ outbound tunnel poll
                            └── smallcloud daemon registers via `cloud link`
```

Two Caddies are required: the daemon's route-table apply (`POST /load`)
replaces Caddy's **entire** config, so it cannot share an instance with
the CP site.

## Prerequisites

- Docker + Compose v2 on the host
- `python3`, `curl` on the host (bootstrap script)
- DNS:
  - `CP_DOMAIN` A record → this host (Caddy gets a real Let's Encrypt cert)
  - `*.<APPS_DOMAIN>` or per-app A records → this host (apps edge is
    HTTP-only on port 8080 — see "App domains" below)
- Ports 80, 443, 8080 reachable inbound

## Bring-up

```sh
cd deploy/staging
cp .env.example .env   # set CP_DOMAIN, APPS_DOMAIN, DAEMON_API_TOKEN
docker compose up -d --build   # first build compiles the Go binaries; be patient
./bootstrap.sh
```

`bootstrap.sh` creates an account, an org (`compute=linked`), a pairing
code, and links the daemon — all idempotent to re-run only in the sense
that it will mint a *new* account/org each time (check `cp_state` volume
before re-running).

Verify:

```sh
curl -fsS https://$CP_DOMAIN/healthz
curl -fsS https://$CP_DOMAIN/v1/daemons -H "Authorization: Bearer $ACCOUNT_TOKEN"
docker compose logs smallcloud | grep -i tunnel   # long-poll established
```

## Deploying an app

App domains on this stack are **HTTP-only** (port 8080) because port 443
belongs to the CP edge. Deploy with an `http://` site address:

```toml
# smallcloud.toml
[app]
name = "hello"
org_id = "<org_id from bootstrap>"
domain = "http://hello.apps.staging.example.com"
port = 8080
```

then `smallcloud deploy` with `SMALLCLOUD_CP_URL=https://$CP_DOMAIN` +
`SMALLCLOUD_CP_TOKEN=$ACCOUNT_TOKEN` (cloud deploy path) or directly
against the daemon (`SMALLCLOUD_DAEMON_URL=http://127.0.0.1:7420` +
`SMALLCLOUD_API_TOKEN`). Traffic: `http://hello.apps.staging.example.com:8080`.

> TLS for app domains is intentionally out of scope for staging —
> production runbooks put apps behind the same 443 edge with real certs.

## Exercising the moat surfaces

- **Export**: `SMALLCLOUD_CP_URL=$CP SMALLCLOUD_CP_TOKEN=$TOKEN smallcloud export <org_id> out.tar.gz` — exercises the ADR-015 push-upload path end to end.
- **Drills/metrics**: `curl http://127.0.0.1:7420/metrics` on the daemon host for `smallcloud_exports_total`, `smallcloud_drills_total`, replica lag gauges.
- **Console**: `https://$CP_DOMAIN/console` — org/daemon/billing views.
- **Stripe rehearsal**: set `STRIPE_SECRET_KEY`/`STRIPE_PRICE_ID`/`SMALLCLOUD_STRIPE_WEBHOOK_SECRET` (test-mode keys) in `.env` before `up`; enables the COMP-02 billing loop without live charges.

## P3a soak: second daemon

Edge read replicas need ≥2 linked daemons in one org. Easiest path:
run a second compose project on another host (or VM) with the same
`CP_DOMAIN`, a different `DAEMON_API_TOKEN`, and run `bootstrap.sh`
there with a different `STAGING_DAEMON_LABEL` — but note bootstrap mints
a *new* org each run. To attach daemon-2 to the **same** org, create
the link manually:

```sh
curl -X POST https://$CP_DOMAIN/v1/links -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' -d '{"org_id":"<same org_id>"}'
# then on daemon-2: smallcloud cloud link https://$CP_DOMAIN <code> daemon-2
```

Apps need `storage.replica_url` on a managed bucket (or
`SMALLCLOUD_HOSTED_COMPUTE=true` + S3 env on the CP) for auto-assignment;
see `docs/designs/` edge-replica docs and ADR-014.

## Teardown

```sh
docker compose down          # add -v to wipe cp_state + daemon state + caddy data
```

## Known staging limitations

- `SMALLCLOUD_CP_STORE=json` — no Litestream/replicas; fine for soak.
- `go run` in containers recompiles on restart; slow but simple.
- App edge is HTTP-only; no wildcard TLS.
- Single CP writer — no reader replicas (`SMALLCLOUD_CP_ROLE=reader` needs sqlite/postgres).
- Daemon runs `SMALLCLOUD_RUNTIME=docker` against the host socket — workloads are siblings of the daemon container, not children.
