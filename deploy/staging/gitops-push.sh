#!/usr/bin/env bash
# Simulate a GitHub push webhook against the staging daemon — the local
# stack has no public URL for github.com to reach, so this forges the
# exact payload + HMAC GitHub would send. The daemon then fetches the
# repo tarball at the resolved SHA via SMALLCLOUD_GIT_TOKEN (codeload).
#
# Usage:
#   GITHUB_WEBHOOK_SECRET=... ./gitops-push.sh owner/repo [branch]
#
# Resolves the branch head SHA with `gh api` (falls back to
# `git ls-remote`). Requires the repo binding to exist already
# (PUT /v1/bindings on the daemon) and the app deployed once.
set -euo pipefail
cd "$(dirname "$0")"

: "${DAEMON_API_PORT:=7420}"
: "${GITHUB_WEBHOOK_SECRET:?set GITHUB_WEBHOOK_SECRET (see .env.example)}"
REPO="${1:?usage: gitops-push.sh owner/repo [branch]}"
BRANCH="${2:-main}"
DAEMON="http://127.0.0.1:${DAEMON_API_PORT}"

die() { echo "gitops-push: $*" >&2; exit 1; }

command -v curl >/dev/null || die "curl required"
command -v python3 >/dev/null || die "python3 required"
command -v openssl >/dev/null || die "openssl required"

# Resolve the head SHA — gh first (handles private repos via gh auth),
# then unauthenticated ls-remote for public repos.
SHA=$(gh api "repos/$REPO/commits/$BRANCH" --jq .sha 2>/dev/null || true)
if [ -z "$SHA" ]; then
  SHA=$(git ls-remote "https://github.com/$REPO" "refs/heads/$BRANCH" | awk '{print $1}')
fi
[ -n "$SHA" ] || die "could not resolve head SHA for $REPO@$BRANCH"

BODY=$(python3 - "$REPO" "$BRANCH" "$SHA" <<'PY'
import json, sys, uuid
repo, branch, sha = sys.argv[1], sys.argv[2], sys.argv[3]
print(json.dumps({
    "ref": f"refs/heads/{branch}",
    "after": sha,
    "repository": {"full_name": repo},
    "pusher": {"name": "gitops-push-sim"},
}))
PY
)
DELIVERY=$(python3 -c 'import uuid; print(uuid.uuid4())')
SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$GITHUB_WEBHOOK_SECRET" -hex | awk '{print $NF}')

echo "==> POST $DAEMON/webhooks/github  repo=$REPO branch=$BRANCH sha=${SHA:0:7}"
curl -fsS -X POST "$DAEMON/webhooks/github" \
  -H 'Content-Type: application/json' \
  -H "X-GitHub-Event: push" \
  -H "X-GitHub-Delivery: $DELIVERY" \
  -H "X-Hub-Signature-256: sha256=$SIG" \
  -d "$BODY"
echo
