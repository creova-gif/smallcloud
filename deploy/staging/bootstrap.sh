#!/usr/bin/env bash
# Bootstrap the staging CP + link the workload daemon.
#
# Creates (re-running mints a NEW account/org/link each time — check the
# cp_state volume before re-running):
#   1. account  (POST /v1/accounts)
#   2. org      (POST /v1/orgs, compute=linked)
#   3. link     (POST /v1/links → pairing code)
#   4. daemon   `smallcloud cloud link` inside the daemon container
#
# Usage:  set -a; . ./.env; set +a; ./bootstrap.sh
set -euo pipefail
cd "$(dirname "$0")"

: "${CP_DOMAIN:=cp.staging.localhost}"
: "${CP_HTTP_PORT:=8088}"
: "${CP_HTTPS_PORT:=8443}"
: "${DAEMON_API_TOKEN:?set DAEMON_API_TOKEN (see .env.example)}"
EMAIL="${STAGING_EMAIL:-staging@smallcloud.local}"
ORG_NAME="${STAGING_ORG:-staging}"
# compute=hosted orgs allow multiple worker daemons (required for the
# P3a edge-replica soak); compute=linked orgs are single-daemon BYO.
ORG_COMPUTE="${STAGING_COMPUTE:-linked}"
DAEMON_LABEL="${STAGING_DAEMON_LABEL:-staging-daemon-1}"
# Loopback HTTP is the data path: cloud-link rejects http for
# non-literal-loopback hostnames, and plaintext never leaves the host.
CP="http://localhost:${CP_HTTP_PORT}"

die() { echo "bootstrap: $*" >&2; exit 1; }

command -v curl >/dev/null || die "curl required"
command -v python3 >/dev/null || die "python3 required (JSON parsing)"
command -v docker >/dev/null || die "docker required"

# The TLS listener needs certs/cp.{crt,key} — generate on first run so
# `docker compose up` doesn't crash caddy-cp. The data path below is
# plaintext loopback and needs no cert.
if [ ! -f certs/cp.crt ]; then
  ./gen-certs.sh
fi
CURL_OPTS=(-fsS)

# field '<json>' '<dotted.path>' — prints the value at path.
field() {
  python3 -c 'import json,sys
d = json.loads(sys.argv[1])
for k in sys.argv[2].split("."):
    d = d[k]
print(d)' "$1" "$2"
}

api() { curl "${CURL_OPTS[@]}" "$@"; }

echo "==> waiting for CP healthz at $CP"
for i in $(seq 1 90); do
  if api "$CP/healthz" >/dev/null 2>&1; then break; fi
  if [ "$i" = 90 ]; then die "CP not healthy after ~3min — check: docker compose logs smallcloud-cp caddy-cp"; fi
  sleep 2
done

echo "==> creating account ($EMAIL)"
ACCT_JSON=$(api -X POST "$CP/v1/accounts" -H 'Content-Type: application/json' \
  -d "{\"email\":\"$EMAIL\"}")
TOKEN=$(field "$ACCT_JSON" token)
ACCT_ID=$(field "$ACCT_JSON" account.id)
AUTH="Authorization: Bearer $TOKEN"

echo "==> creating org '$ORG_NAME' (compute=linked)"
ORG_JSON=$(api -X POST "$CP/v1/orgs" -H "$AUTH" -H 'Content-Type: application/json' \
  -d "{\"name\":\"$ORG_NAME\",\"compute\":\"$ORG_COMPUTE\"}")
ORG_ID=$(field "$ORG_JSON" id)

echo "==> creating daemon link for org $ORG_ID"
LINK_JSON=$(api -X POST "$CP/v1/links" -H "$AUTH" -H 'Content-Type: application/json' \
  -d "{\"org_id\":\"$ORG_ID\"}")
CODE=$(field "$LINK_JSON" code)

echo "==> linking daemon via smallcloud cloud link (inside container)"
docker compose exec -T \
  -e SMALLCLOUD_DAEMON_URL=http://127.0.0.1:7420 \
  smallcloud go run ./cli/cmd/smallcloud cloud link "$CP" "$CODE" "$DAEMON_LABEL"

echo
echo "bootstrap complete."
echo "  account token (shown once — store it): $TOKEN"
echo "  org_id: $ORG_ID   account_id: $ACCT_ID"
echo "  console: $CP/console  (browser will warn — self-signed cert)"
echo "Verify tunnel: docker compose logs -f smallcloud | grep -i tunnel"
