#!/usr/bin/env bash
# smallcloud edge-replica production measurement harness (MOAT-SCALE-05).
#
# Measures, against a live deploy/prod stack:
#   1. Read latency   — public domain (writer path) vs edge replica
#                       (RO container on the replica node, via SSH).
#   2. Replica lag    — sampled from the replica daemon's /v1/status.
#   3. Failover RTO   — POST /v1/apps/<org>/<app>/promote {"drill":true}
#                       on the CP, then poll the public domain until it
#                       serves 200 again through the steered route.
#   4. Data continuity— item count before vs after the drill.
#   5. Cost estimate  — node-hours + S3 PUT/GET table (parameters only;
#                       plug in your provider's prices).
#
# Prereqs: ssh access to both nodes (for loopback-only daemon/replica
# ports), curl, python3. Run from anywhere that can reach CP_DOMAIN and
# SSH to the nodes.
#
# Usage:
#   set -a; . ./measure.env; set +a; ./measure.sh [--skip-drill]
#
# See measure.env.example for every knob.
set -euo pipefail

SKIP_DRILL=0
[ "${1:-}" = "--skip-drill" ] && SKIP_DRILL=1

: "${CP_URL:?}" "${CP_ACCOUNT_TOKEN:?}" "${ORG_ID:?}" "${APP_NAME:?}"
: "${APP_DOMAIN:?}" "${NODE1_SSH:?}" "${NODE2_SSH:?}"
: "${DAEMON1_TOKEN:?}" "${DAEMON2_TOKEN:?}"
DAEMON_PORT_PRIMARY=${DAEMON_PORT_PRIMARY:-7420}
DAEMON_PORT_REPLICA=${DAEMON_PORT_REPLICA:-7421}
SAMPLES=${SAMPLES:-30}
NODE_HOURLY_USD=${NODE_HOURLY_USD:-0.005}   # e.g. $0.005 ≈ t3.small-ish; set yours
S3_MONTHLY_USD=${S3_MONTHLY_USD:-1.0}

ORG_APP="${ORG_ID}/${APP_NAME}"
STATUS_PATH="/v1/status?org_id=${ORG_ID}&app_name=${APP_NAME}"

die() { echo "measure: $*" >&2; exit 1; }
command -v ssh >/dev/null || die "ssh required"
command -v python3 >/dev/null || die "python3 required"

# status_json <ssh-target> <port> <token> — daemon status via SSH loopback.
status_json() {
  ssh -o ConnectTimeout=10 -o BatchMode=yes "$1" \
    "curl -fsS -m 10 -H 'Authorization: Bearer $3' http://127.0.0.1:$2${STATUS_PATH}"
}

# replica_upstream <ssh-target> <port> <token> — prints host:port of the
# RO replica container on that node (empty if none).
replica_upstream() {
  status_json "$1" "$2" "$3" | python3 -c '
import json,sys
try:
    r=(json.load(sys.stdin).get("edge_replica") or {})
    print(r.get("upstream") or "")
except Exception:
    pass'
}

# pct <samples-file> <p> — percentile of curl time_total samples.
pct() {
  python3 -c 'import sys
v=sorted(float(x) for x in open(sys.argv[1]) if x.strip())
if not v: sys.exit(1)
k=(len(v)-1)*float(sys.argv[2])/100
f=int(k); c=min(f+1,len(v)-1)
print(f"{v[f]+(v[c]-v[f])*(k-f):.1f}")' "$1" "$2"
}

probe() { # probe <url> <outfile> [extra curl args...]
  local url=$1 out=$2; shift 2
  : > "$out"
  for _ in $(seq "$SAMPLES"); do
    curl -sk -o /dev/null -m 15 -w '%{time_total}\n' "$@" "$url" >> "$out" || echo 999 >> "$out"
  done
}

summarize() { # summarize <label> <samples-file>
  python3 -c 'import sys
v=[float(x) for x in open(sys.argv[2]) if x.strip()]
v.sort()
n=len(v)
if not n: print(f"{sys.argv[1]}: no samples"); sys.exit(0)
def q(p):
    k=(n-1)*p/100; f=int(k); c=min(f+1,n-1)
    return v[f]+(v[c]-v[f])*(k-f)
print(f"{sys.argv[1]}: n={n} p50={q(50):.1f}ms p95={q(95):.1f}ms max={v[-1]*1000:.0f}ms")' "$1" "$2"
}

echo "== smallcloud prod measurement =="
echo "app: https://${APP_DOMAIN}  samples: ${SAMPLES}"

# --- discover topology -------------------------------------------------
echo "-- topology"
UP1=$(replica_upstream "$NODE1_SSH" "$DAEMON_PORT_PRIMARY" "$DAEMON1_TOKEN")
UP2=$(replica_upstream "$NODE2_SSH" "$DAEMON_PORT_REPLICA" "$DAEMON2_TOKEN")
echo "node1 replica upstream: ${UP1:-none}   node2 replica upstream: ${UP2:-none}"
[ -n "$UP2" ] || die "node2 reports no edge replica — is the shadow deployed?"
REP_HOSTPORT=${UP2#127.0.0.1:}; REP_HOSTPORT=${REP_HOSTPORT#localhost:}
REP_PORT=${REP_HOSTPORT##*:}

# --- 1. read latency ----------------------------------------------------
echo "-- read latency (writer path vs replica)"
probe "https://${APP_DOMAIN}/items" /tmp/sc-measure-public.txt
# Replica read goes over SSH to the replica node's loopback port.
ssh -o BatchMode=yes "$NODE2_SSH" "for i in \$(seq $SAMPLES); do curl -s -o /dev/null -m 15 -w '%{time_total}\\n' http://127.0.0.1:${REP_PORT}/items || echo 999; done" > /tmp/sc-measure-replica.txt
summarize "public domain (writer)" /tmp/sc-measure-public.txt
summarize "edge replica (node2 RO) " /tmp/sc-measure-replica.txt

# --- 2. replica lag -----------------------------------------------------
echo "-- replica lag"
for i in 1 2 3; do
  LAG=$(status_json "$NODE2_SSH" "$DAEMON_PORT_REPLICA" "$DAEMON2_TOKEN" | python3 -c '
import json,sys
r=(json.load(sys.stdin).get("edge_replica") or {})
print(f"{r.get('state','?')} {r.get('lag_seconds',-1):.1f}s")')
  echo "  sample$i: $LAG"; sleep 5
done

# --- 3. data continuity baseline ---------------------------------------
ITEMS_BEFORE=$(curl -sk -m 15 "https://${APP_DOMAIN}/items" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(len(d) if isinstance(d,list) else "?")')
echo "items before drill: $ITEMS_BEFORE"

# --- 4. failover drill --------------------------------------------------
if [ "$SKIP_DRILL" = "0" ]; then
  echo "-- failover drill (promote ${ORG_APP})"
  T0=$(python3 -c 'import time; print(time.time())')
  curl -fsS -m 15 -X POST "${CP_URL}/v1/apps/${ORG_APP}/promote" \
    -H "Authorization: Bearer ${CP_ACCOUNT_TOKEN}" -H 'Content-Type: application/json' \
    -d '{"drill":true}' > /tmp/sc-measure-promote.json || die "promote call failed"
  python3 -m json.tool /tmp/sc-measure-promote.json | head -20

  # Poll the public domain until it serves 200 again (steered route live).
  STEERED=0
  for i in $(seq 120); do
    CODE=$(curl -sk -o /dev/null -m 10 -w '%{http_code}' "https://${APP_DOMAIN}/healthz" || echo 000)
    if [ "$CODE" = "200" ]; then STEERED=$i; break; fi
    sleep 1
  done
  T1=$(python3 -c 'import time; print(time.time())')
  [ "$STEERED" -gt 0 ] || die "domain never recovered within 120s of promote"
  python3 -c "import sys; print(f'domain recovered after ~{float(sys.argv[1])-float(sys.argv[2]):.1f}s ({sys.argv[3]} polls)')" "$T1" "$T0" "$STEERED"

  # Post-failover write + read-through-steer check.
  W=$(curl -sk -m 15 -X POST "https://${APP_DOMAIN}/items" -H 'Content-Type: application/json' \
      -d "{\"org_id\":\"${ORG_ID}\",\"name\":\"measure-drill-${RANDOM}\"}")
  echo "post-failover write: $W"
  ITEMS_AFTER=$(curl -sk -m 15 "https://${APP_DOMAIN}/items" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(len(d) if isinstance(d,list) else "?")')
  echo "items after drill: $ITEMS_AFTER (before: $ITEMS_BEFORE)"

  # Fetch the failover receipt for the record.
  curl -fsS -m 15 "${CP_URL}/v1/apps/${ORG_APP}/failover" \
    -H "Authorization: Bearer ${CP_ACCOUNT_TOKEN}" | python3 -m json.tool | tail -30 || true
fi

# --- 5. cost estimate ---------------------------------------------------
echo "-- cost estimate (plug in your provider prices via env)"
python3 - <<EOF
nodes = 2
node_hr = float("$NODE_HOURLY_USD")
s3 = float("$S3_MONTHLY_USD")
hours_month = 730
compute = nodes * node_hr * hours_month
print(f"  compute: {nodes} nodes x \${node_hr}/hr x {hours_month}h = \${compute:.2f}/mo")
print(f"  object storage + requests (estimate): \${s3:.2f}/mo")
print(f"  total edge-replica stack estimate: \${compute + s3:.2f}/mo")
print("  NOTE: this is infra cost only — compare against the read-latency")
print("  and failover-RTO numbers above for the moat's value claim.")
EOF

echo "== done =="
