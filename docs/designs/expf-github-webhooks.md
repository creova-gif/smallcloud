# EXP-F: Inbound GitHub Webhooks — Design Doc

Status: approved (Phase-2 gate for EXP-F)
Depends on: EXP-0 (source_ref + DeployWithSource funnel), EXP-D (previews)
Phase: 2, order 3 of 3 (C → D → F)

## Scope

Inbound webhooks for exposed daemons — the queue-and-poll relay for
non-exposed daemons is hosted control-plane work (EXP-B). Today
`handleGitHubWebhook` verifies HMAC + audits the push but never deploys;
this phase adds the **binding registry**, the **push→deploy trigger**,
the **pull source transport**, and **PR→preview** wiring (D13's hook).

Outbound GitHub API calls: **commit statuses shipped** — `SMALLCLOUD_GIT_TOKEN`
posts `smallcloud/deploy` / `smallcloud/preview` statuses (success carries the
preview URL as `target_url`) through `StatusPoster`, same fixed-host allowlist
discipline as the codeload fetcher. **PR comments shipped (EXP-F P3)** —
`daemon/pr_comments.go` upserts one managed comment per PR on preview
ready/failed/closed and fork-skip, keyed on an HTML marker so `synchronize`
pushes update in place.

## Binding registry (spoof fix)

Today `repository.full_name` splits straight into `org/app` — any repo
named `org/app` can deploy into that tenant. Replaced by an explicit,
operator-registered binding:

```go
type RepoBinding struct {
    Repo    string `json:"repo"`     // "owner/name" (case-insensitive)
    OrgID   string `json:"org_id"`
    AppName string `json:"app_name"`
    Branch  string `json:"branch"`   // "" = repo default branch
}
```

Persisted in `DaemonState.Bindings`; admin API under the token gate:

```
PUT    /v1/bindings   {repo, org_id, app_name, branch?}
GET    /v1/bindings   → {bindings:[...]}
DELETE /v1/bindings?repo=owner/name
```

CLI: `smallcloud bind <owner/repo> <dir>` / `bindings` / `unbind <repo>`.
MCP: `gitops_bind` / `gitops_unbind` / `gitops_bindings` (registry +
drift-test parity).

## Source transport: HTTPS tarball (not git clone)

D14's pull transport lands here as a **HTTP tarball fetch**, not a git
subprocess — no git binary, and it lands in the same hardened tar
pipeline as uploads:

`GET https://codeload.github.com/{repo}/tar.gz/{sha}` → gunzip →
`SourceStore.StageUpload` → `DeployWithSource(cfg, releaseID, ref)`.

**SSRF allowlist (design-gate item):** the fetch URL is *constructed*,
never taken from the payload — `https://codeload.github.com` host is a
constant, repo comes from the bound registry (validated `owner/name`),
ref is validated `[a-f0-9]{7,64}` or `[a-zA-Z0-9/_-]{1,255}`. No
`file:///`, no IPs, no payload-derived hosts, scheme pinned https.

**Credentials:** `SMALLCLOUD_GIT_TOKEN` → `Authorization: Bearer` header
(single operator token covers the daemon's bound repos; per-installation
creds are EXP-B hosted work). Public repos work with no token.

## Webhook behavior

`POST /webhooks/github` (public route — HMAC is the auth):

1. HMAC verify (existing) → parse event.
2. `X-GitHub-Delivery` GUID → dedupe set (bounded ~1k, in-memory). The
   durable dedupe is release_id: `push-<sha7>` → `DeployWithSource`
   idempotency makes restarts replay-safe.
3. **push**: bound repo + matching branch (binding.Branch, else the
   payload's `repository.default_branch`) → ack 202 immediately, deploy
   async (webhook must ack fast); result → `gitops_deploy` audit.
   Unbound/wrong-branch → 202 `{deploy:false, reason}` + `gitops_unbound`
   audit (202 so GitHub doesn't retry-storm).
4. **pull_request**: bound repo only. `opened`/`synchronize` →
   `DeployPreview` (preview_id `pr<N>`) → `gitops_preview` audit.
   `closed` → `DeletePreview`. Preview config = bound app's meta
   (inherited source is the pushed SHA's tarball for that PR's head).
   Preview storm bound + caps from EXP-D apply unchanged.
5. Unknown event types → 202 ignored.

All deploy work is async post-ack; errors never return to GitHub — they
land in the audit log (`gitops_deploy_failed`, `gitops_preview_failed`).

## Config for the deploy

Bound repo deploy uses the app's existing `appMeta` (domain, resources,
healthcheck, env) to rebuild a cfg — same inheritance shape as
`DeployPreview`'s parent-derived config, minus `Preview`. If the bound
app has never deployed, the webhook 202s with `reason:"app_not_deployed"`
— a binding alone doesn't create an app (first deploy must come from
CLI/agent so domain/budget/env exist).

## Failure modes

| Case | Behavior |
|---|---|
| No webhook secret | 503 (existing) |
| Bad signature | 401 (existing) |
| Unbound repo | 202 `unbound_repo` + audit |
| Push to non-bound branch | 202 `branch_not_bound` |
| Bound app never deployed | 202 `app_not_deployed` + audit |
| Tarball fetch fails | async → `gitops_fetch_failed` audit |
| Delivery GUID replay | 202 `duplicate_delivery` |
| Repo value not `owner/name` | binding PUT rejects (VALIDATION) |

## Tests (test-plan: binding registry — spoofed repo → reject; replay dedupe)

- Unbound repo push → 202 `unbound_repo`, no deploy.
- Bound repo + wrong branch → `branch_not_bound`.
- Bound repo + push → async deploy recorded (fetch stubbed — the fetch
  is behind an injectable `SourceFetcher` so tests don't hit GitHub).
- pull_request opened → preview exists (fetch stubbed); closed → gone.
- Duplicate `X-GitHub-Delivery` → `duplicate_delivery`, no second deploy.
- Binding PUT/GET/DELETE round-trip + VALIDATION on `bad-repo-value`.

## Explicitly not in scope

- Queue-and-poll relay for non-exposed daemons (EXP-B).
- Per-installation GitHub App credentials, PR comments, commit statuses
  (need the App token model — EXP-B).
- Git hosts other than github.com (allowlist is a constant by design).
