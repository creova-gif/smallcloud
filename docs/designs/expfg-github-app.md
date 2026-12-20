# EXP-F completion — installable GitHub App credentials

Status: implemented through P2 (daemon P1 in #16; hosted CP P2 adds
pkg/githubapp shared client, cp/githubapp.go registry + manifest/install
flow, /v1/daemons/github-token vending, daemon cloudGitToken pull)
Gate: this doc precedes implementation (per-phase design-doc gate)
Plan ref: next-wave EXP-F — "installable GitHub App — per-installation
creds"; completes `docs/designs/expf-github-webhooks.md`'s deferred
item ("per-installation GitHub App credentials … need the App token
model").

## Problem

GitOps today authenticates to github.com with a single operator PAT:
`SMALLCLOUD_GIT_TOKEN` is a static bearer used for codeload tarball
fetches and commit-status posts. That is the wrong credential shape for
a multi-tenant platform:

- One token = one human's grants. It sees every repo that human can
  reach, and it dies when they leave or rotate it.
- No install UX — customers must hand over a PAT, which is a support
  and security burden.
- No per-installation scoping — we can't prove which repos an
  installation actually granted, so bindings stay self-asserted.

A GitHub App fixes all three: customers install it on selected repos,
GitHub issues short-lived installation tokens scoped to exactly those
repos and declared permissions, and webhook payloads carry
`installation.id` so deliveries self-identify their credential.

## Credential model

```
App (registered once by operator)
  app_id + private_key (PEM)  →  JWT (RS256, iss=app_id, 10min exp)
        │
        ▼  POST /app/installations/{id}/access_tokens  (JWT auth)
installation access token  (1h, permissions: contents:read,
                            statuses:write, pull_requests:read;
                            repos: only what the user selected)
        │
        ▼  cached per installation until exp-60s
used for: codeload fetch? NO — tarball fetch uses the *user's*
          installation token via api.github.com/repos/{o}/{r}/tarball/{ref}
          (or codeload + token header, same as today)
        used for: POST /repos/{o}/{r}/statuses/{sha}
```

Two surfaces consume credentials today — `SourceFetcher` (codeload) and
`StatusPoster` (commit statuses). Both already sit behind injectable
interfaces, so the App token model slots in without touching trigger
logic:

```go
type TokenSource interface {
    // TokenFor returns a credential for repo's installation, or ""
    // when the repo has no App installation (public repos still work
    // tokenless; PAT fallback covers uninstalled private repos).
    TokenFor(ctx context.Context, repo string) (string, error)
}
```

`codeloadFetcher`/`githubStatusPoster` take a `TokenSource` instead of
a static token env read. Resolution order per repo:

1. App installation token (if a binding maps repo → installation)
2. `SMALLCLOUD_GIT_TOKEN` PAT (existing escape hatch, unchanged)
3. none (public repos)

## Installation registry (daemon-side, v1)

For BYO daemons the operator owns the App and installs it themselves;
per-customer installs matter on the hosted CP. v1 keeps the registry
on the daemon, next to `DaemonState.Bindings`:

```go
type AppInstallation struct {
    ID             int64    `json:"id"`              // installation.id
    AccountLogin   string   `json:"account_login"`   // org/user that installed
    RepositorySelection string `json:"repository_selection"` // all|selected
    RepoFullNames  []string `json:"repo_full_names"` // from installation/repositories webhook
    CreatedAt      string   `json:"created_at"`
}
```

Persisted in daemon state; populated two ways:

- **`installation` + `installation_repositories` webhook events** —
  GitHub sends these to the same `/webhooks/github` endpoint when the
  App is installed/repo set changes. HMAC already verified; the
  handler upserts `AppInstallation` (this also *proves* the repo set —
  `repo_full_names` becomes the authoritative allowlist for binding
  PUTs on App-managed repos).
- **Manual `smallcloud github-app register --installation <id>`** —
  escape hatch for daemons that can't receive the installation
  webhook (non-exposed). Fetches repo list via the JWT→token flow once.

App credentials themselves come from env, never the repo:
`SMALLCLOUD_GITHUB_APP_ID`, `SMALLCLOUD_GITHUB_APP_PRIVATE_KEY`
(PEM path or inline), optional `SMALLCLOUD_GITHUB_APP_CLIENT_ID/SECRET`
only needed for the OAuth install redirect (CP-side, phase 2).

## Webhook routing change

Today `repository.full_name` → binding lookup is the only routing.
With Apps, `installation.id` in the payload selects the credential —
but routing still goes through `RepoBinding` (explicit operator
mapping repo→org/app stays; the App proves *access*, the binding
proves *intent*). Additional check: if the repo's installation is
known, the delivery's `installation.id` must match the binding's
recorded installation — a webhook signed with a *different* App's
secret can't spoof (secrets are per-App; our endpoint only accepts our
App's secret anyway, but the check is cheap defense-in-depth).

## Phasing

- **P1 (daemon):** `TokenSource` seam + `githubAppTokenSource`
  (JWT sign → installation token mint → cache), `AppInstallation`
  registry + `installation`/`installation_repositories` webhook
  handling, `github-app register` CLI, PAT fallback preserved.
  Fetcher/poster resolve per-repo. Public repos unchanged.
- **P2 (hosted CP):** manifest flow (`GET /v1/github-app/manifest`
  → POST to github.com → callback with code → App created), OAuth
  install redirect for customer orgs, per-org installation records in
  `cp_state`, CP-side token minting so hosted daemons never see the
  App private key (they receive short-lived installation tokens via
  the existing managed-bucket-style credential pull). **Shipped:**
  `pkg/githubapp` shared client (JWT, token mint/cache, manifest
  exchange, webhook parse, repo resolution), `cp/githubapp.go`
  (`OrgGitHubApp` in `cp_state`, manifest/callback/install routes,
  `GET /v1/daemons/github-token`, `applyGitHubAppEvent` webhook hook),
  daemon `cloudGitToken` pull in the `TokenSource` chain
  (local App → CP-vended → PAT). Enabled by
  `SMALLCLOUD_GITHUB_OAUTH_CLIENT_ID/SECRET` +
  `SMALLCLOUD_CP_PUBLIC_URL`.
- **P3:** PR review comments via installation token (the deferred
  item from expf doc), fine-grained permission audit, token-usage
  metrics. **Shipped (comments):** `daemon/pr_comments.go` —
  `PRCommenter`/`githubPRCommenter` upserts one managed comment per
  PR (marker `<!-- smallcloud-preview -->`, GET→PATCH-or-POST on the
  issue-comments API) on preview ready / failed / closed and on the
  fork-skip path; tokens resolve through the same `TokenSource` chain
  as the status poster (App → CP-vended → PAT), commenter enabled
  whenever any forge credential path exists. Failures audit as
  `gitops_comment_failed`, never propagate. **Tail shipped:**
  least-privilege manifest audit (`contents:read`, `statuses:write`,
  `issues:write` for PR comments, `metadata:read` — `contents:write`
  and unused `pull_requests` removed), `Minter.Stats()` mint/hit
  counters surfaced on daemon `/metrics`
  (`smallcloud_githubapp_token_mints_total`,
  `…_cache_hits_total`), and `OrgGitHubApp.token_vends` counting
  daemon token pulls on the CP.

## Failure modes

| Case | Behavior |
|---|---|
| No App creds configured | TokenSource returns "" → PAT fallback → public/no-auth — identical to today |
| JWT mint fails (bad key) | logged once per call site; fetch falls back to PAT if set, else 401 surfaces as `gitops_fetch_failed` audit |
| Installation token expired | cache checks exp-60s; mint failure retries next call with backoff |
| `installation` event for unknown repo set | registry upserts empty list — bindings to those repos fail VALIDATION until `installation_repositories` arrives |
| Webhook `installation.id` ≠ binding's | delivery accepted (HMAC is auth) but deploy skipped + `gitops_install_mismatch` audit — never silently route |
| Private key in env is huge | accepted (GitHub PEMs ~1.7k chars); documented `FILE` path variant preferred |

## Test seams

- `TokenSource` is an interface — tests inject a fake returning
  `"tok-test"`; assert fetcher sends `Authorization: Bearer tok-test`.
- JWT mint is pure RS256 — test signs with a generated test key,
  verifies claims (iss, iat, exp ≤ 10min).
- Token cache: fake HTTP server returns token with `expires_at`;
  assert second call within TTL doesn't re-hit the API, post-expiry
  does.
- `installation` webhook: signed fixture → registry row; binding PUT
  against uninstalled repo → VALIDATION.
- No live GitHub calls in tests (same discipline as SourceFetcher).

## Non-goals

- GitHub Enterprise Server — host stays `api.github.com` constant,
  same allowlist discipline as codeload.
- User-to-server OAuth for reading user repos — App installations
  cover the GitOps use case; OAuth is CP-phase-2 install plumbing only.
- Replacing `SMALLCLOUD_GIT_TOKEN` — it remains the BYO escape hatch.
