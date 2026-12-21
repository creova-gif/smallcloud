#!/usr/bin/env bash
# Link the edge daemon (smallcloud-edge) to an EXISTING org — the P3a
# soak needs ≥2 daemons in one org, and bootstrap.sh mints a new org
# each run, so this script only does steps 3+4 against a known org.
#
# Usage:
#   STAGING_ACCOUNT_TOKEN=sc_acct_... STAGING_ORG_ID=org_... ./bootstrap-edge.sh
#
# (STAGING_ACCOUNT_TOKEN is the account bearer printed by bootstrap.sh;
#  STAGING_ORG_ID is the org id it printed. Both are required — the CP
#  has no "list orgs for daemon" shortcut for link minting.)
set -euo pipefail
cd "$(dirname "$0")"

: "${CP_HTTP_PORT:=8088}"
: "${DAEMON2_API_TOKEN:?set DAEMON2_API_TOKEN (see .env.example)}"
: "${STAGING_ACCOUNT_TOKEN:?set STAGING_ACCOUNT_TOKEN (from bootstrap.sh output)}"
: "${STAGING_ORG_ID:?set STAGING_ORG_ID (from bootstrap.sh output)}"
EDGE_LABEL="${STAGING_EDGE_LABEL:-staging-edge-1}"
CP="http://localhost:${CP_HTTP_PORT}"

die() { echo "bootstrap-edge: $*" >&2; exit 1; }

command -v curl >/dev/null || die "curl required"
command -v python3 >/dev/null || die "python3 required (JSON parsing)"
command -v docker >/dev/null || die "docker required"

field() {
  python3 -c 'import json,sys
d = json.loads(sys.argv[1])
for k in sys.argv[2].split("."):
    d = d[k]
print(d)' "$1" "$2"
}

echo "==> waiting for CP healthz at $CP"
for i in $(seq 1 90); do
  if curl -fsS "$CP/healthz" >/dev/null 2>&1; then break; fi
  if [ "$i" = 90 ]; then die "CP not healthy — docker compose up -d first"; fi
  sleep 2
done

echo "==> minting daemon link for org $STAGING_ORG_ID"
LINK_JSON=$(curl -fsS -X POST "$CP/v1/links" \
  -H "Authorization: Bearer $STAGING_ACCOUNT_TOKEN" \
  -H 'Content-Type: application/json' \
  -d "{\"org_id\":\"$STAGING_ORG_ID\"}")
CODE=$(field "$LINK_JSON" code)

echo "==> linking smallcloud-edge via cloud link (inside container)"
docker compose exec -T \
  -e SMALLCLOUD_DAEMON_URL=http://127.0.0.1:7421 \
  smallcloud-edge go run ./cli/cmd/smallcloud cloud link "$CP" "$CODE" "$EDGE_LABEL"

echo
echo "edge daemon linked."
echo "  Verify: docker compose logs -f smallcloud-edge | grep -i tunnel"
echo "  Daemon API: http://127.0.0.1:7421  (token: DAEMON2_API_TOKEN)"
