# deploy/prod — multi-node measurement deployment

Stands up the smallest real deployment that exercises the full
edge-replica moat: **CP host + two workload nodes in different
failure domains**, with `SMALLCLOUD_PUBLIC_HOST` set so ADR-017
proxy-handoff steering works cross-host. Purpose: produce the
production cost/latency numbers MOAT-SCALE-05 is gated on.

This is a measurement scaffold, not a hardened production offering —
TLS for app domains uses Caddy's internal CA (clients warn; the
harness uses `curl -k`), and CP state is a JSON file.

## Topology

```
                 ┌──────────────┐
   console/API ──┤ caddy-cp     ├── smallcloud-cp ── S3 (managed bucket)
   (ACME TLS)    └──────────────┘        │
                          ▲              │ daemon link + wants/status
            ┌─────────────┴───┐   ┌──────┴─────────┐
            │ node-1          │   │ node-2         │
            │ daemon + caddy  │   │ daemon + caddy │
            │ = initial writer│   │ = RO shadow    │
            └─────────────────┘   └────────────────┘
```

- `*.apps.<domain>` DNS → **node-1** edge permanently. After failover,
  node-1's Caddy keeps the domain and proxies to node-2's advertised
  `steer_addr`; after failback it proxies back. Node-1 going dark is
  the honest degraded state (documented in ADR-017 — DNS failover is
  out of scope).
- `cp.<domain>` DNS → CP host. Remote daemons require `https` for
  cloud-link, hence real ACME here.

## Prereqs

- 3 hosts (CP + 2 nodes), Docker + compose plugin, public :80/:443 on
  CP host and both nodes.
- DNS: `cp.<domain>`, `node1.<domain>`, `node2.<domain>`, and a
  wildcard `*.apps.<domain>` → node-1.
- An S3-compatible bucket + creds reachable from all three hosts
  (real S3/R2/MinIO — not the optional selfhost-s3 profile unless you
  must).
- A GitHub PAT (`GIT_TOKEN`) if the soak app deploys from a repo.

## Deploy

```bash
# CP host
cd deploy/prod
cp .env.example .env   # fill CP_DOMAIN, S3_*, tokens
# .env on CP host needs: CP_DOMAIN, S3_BUCKET, S3_REGION, S3_ENDPOINT,
#   S3_ACCESS_KEY, S3_SECRET_KEY, SMALLCLOUD_HOSTED_COMPUTE=true
docker compose -f docker-compose.cp.yml up -d --build

# Each node (same directory, node-specific .env)
cp .env.node.example .env   # fill NODE_PUBLIC_HOST, tokens, state dir
docker compose -f docker-compose.node.yml up -d --build
# NODE_STATE_DIR must be an absolute host path — the daemon bind-mounts
# it into app containers at the identical path (same constraint as
# staging; see docker-compose.node.yml comment).
```

## Link daemons + deploy the soak app

1. Create account/org via the CP console or API (see
   `deploy/staging/bootstrap.sh` for the call sequence — it works
   against any CP URL).
2. On each node, link its daemon:
   `smallcloud cloud link https://cp.<domain> <pairing-code> <label>`
   (run inside the daemon container or with `SMALLCLOUD_DAEMON_URL`
   pointed at the node-local API).
3. Deploy `creova-gif/smallcloud-soak-app` (or any sqlite app) to the
   org with `read_replicas` enabled — CP auto-assigns a shadow to the
   second `edge_reads`-capable daemon.

## TLS for app domains (ADR-017 steering requirement)

The steered hop is node-1 Caddy → `https://<NODE_PUBLIC_HOST>` with
the **app domain's** Host header, so node-2's Caddy must serve a cert
the proxy trusts for `*.apps.<domain>`. Options:

- **Wildcard cert via DNS-01** on both node Caddies (recommended):
  add `tls { dns cloudflare {env.CF_API_TOKEN} }` (or your provider)
  to the daemon-rendered config — requires a small daemon/router
  change to inject the tls directive; tracked as follow-up.
- **Internal CA everywhere**: works for measurement with `curl -k`
  but the proxy hop will fail TLS verification — for the scaffold,
  set `SMALLCLOUD_PUBLIC_HOST=http://<node>:<caddy-http-port>` only if
  you also run a plaintext app-edge listener; not recommended publicly.

For the first measurement run, the simplest honest path is **same-LAN
nodes** (e.g. two VMs in one VPC): set `SMALLCLOUD_PUBLIC_HOST` to the
node's private IP with an http app-edge, or accept that cross-host
steering is exercised only after the wildcard-cert follow-up lands.
Staging already proved the steering logic; prod measurement mainly
needs real latency/cost numbers.

## Measure

```bash
cp measure.env.example measure.env   # fill CP_URL, tokens, SSH targets
./measure.sh             # latency + lag + failover drill + cost table
./measure.sh --skip-drill
```

Output feeds directly into `docs/strategy/moat-register.yaml`
(SCALE-05 `latest_result` / `evidence`) — record p50/p95 read latency
(writer vs replica), replica lag, domain-recovery time, and the cost
estimate.

## Teardown

`docker compose -f docker-compose.node.yml down` on each node,
`docker compose -f docker-compose.cp.yml down` on the CP host. State
lives in `NODE_STATE_DIR` / the `cp_state` volume.
