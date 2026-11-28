# EXP-D: Preview Environments — Design Doc

Status: approved (Phase-2 gate for EXP-D)
Depends on: EXP-0 (route table + source_ref + AppMeta persistence), EXP-G (metering)
Phase: 2, order 2 of 3 (C → D → F)

## Scope

An ephemeral app at its own URL, TTL-bound, torn down automatically.
Trigger (D13): `smallcloud deploy --preview` + `POST /v1/preview` +
agent tool — CLI/manual first; PR-triggered previews activate when
EXP-F's webhooks land. Preview placement is daemon-local (no scheduling —
`SelectNode`/`MaxApps` stay unscheduled per plan:110).

## Model

A preview **is a normal app entry** under the parent's org (deepest
reuse: deploy, metering, route table, halt, delete paths all apply).
Its identity is a derived slug:

```
preview slug   = <parent-app>-p<id>   (id: 6-char alnum, caller or generated)
preview domain = <slug>.preview.<base-domain>
                 base-domain = parent's domain minus its first label
```

`micro-crm` at `micro-crm.smallcloud.dev` → `micro-crm-pa1b2c3.preview.smallcloud.dev`.
Slug chars `[a-z0-9-_]` already pass `IsValidSlug`; slugs are
length-bounded (parent ≤ 45 chars → slug ≤ 62).

`AppMeta.Preview` (persisted — survives restart):

```go
type PreviewMeta struct {
    ParentApp string    `json:"parent_app"`
    PreviewID string    `json:"preview_id"`
    ExpiresAt time.Time `json:"expires_at"`
    MaxUSD    float64   `json:"max_usd"`
}
```

**DNS/TLS:** default strategy per plan — operator provisions a DNS-01
`*.preview.<base-domain>` wildcard cert once (Caddy `tls` block for the
preview zone); self-host/laptop path: `.localhost` base works with no
cert (browsers resolve `*.localhost` to loopback). Caddy on-demand TLS
for preview domains is rejected unless fronted by an ask/allowlist
endpoint — unauthenticated on-demand issuance is an abuse vector.

## API + CLI

```
POST   /v1/preview        {org_id, app_name, preview_id?, ttl_seconds?,
                           max_usd?, release_id, source_ref?, config}
                           → {preview_id, slug, url, expires_at}
DELETE /v1/preview?org_id&app_name&preview_id → {deleted: true}
GET    /v1/previews?org_id&app_name           → {previews: [...]}
```

- `source_ref` optional — defaults to the parent's current SourceRef
  (preview "the running code" without re-upload; explicit ref previews a
  branch).
- `ttl_seconds` default 86400 (24h), max 7d — TTL is persisted metadata;
  the reaper rebuilds its schedule from appMeta on restart.
- `max_usd` default = 10% of the parent's `max_monthly_usd`, bounded to
  the parent cap itself.
- Config inherits parent cfg with domain/slug overridden — `config` in
  the request overrides inherited fields.

CLI: `smallcloud deploy --preview <dir>` tars + uploads source (EXP-0
path) then POSTs /v1/preview; prints the preview URL. Agent tool
`preview_deploy`/`preview_delete`/`preview_list` added to the EXP-A
registry — the drift test forces mux + CLI parity.

## Budget: hierarchical accounting

Previews register their own budget key `org/<slug>` with
`max_monthly_usd = max_usd` (10% default) — metering already credits
slug keys via route iteration (EXP-G), so no metering change.

Parent sharing (plan:110): `d.RecordSpend` learns the parent link from
`appMeta` — after recording spend for a key whose meta is a preview, it
evaluates `aggregate(parent) = state[parent] + Σ preview children` and,
on breach, **halts the preview, not the parent** (previews are
expendable before production). Parent-side `CheckAllowed` aggregates
children so a new parent deploy can't be pushed over by live previews.
Org quota already aggregates `org/*` — no change needed there.

## Lifecycle: drain-then-teardown + reaper

`reapPreviews(ctx)` goroutine (serve mode, alongside StartMetering —
same injected-ticker pattern for tests):

1. Scan `appMeta` for `Preview.ExpiresAt <= now` (restart case: past-due
   entries reap on first scan — orphans can't leak).
2. `HaltRoute(slug)` → drain window (`SMALLCLOUD_PREVIEW_DRAIN`, default
   5s) → `DeleteApp(org, slug)` (existing: stops containers, deletes
   route + meta + cgroups).
3. Audit `preview_expired` on the parent key; remove the preview's
   budget state so stale keys don't inflate OrgSummary.

Storm bound: live previews per parent ≤ `previewMaxPerApp` (default 4,
`SMALLCLOUD_PREVIEW_MAX_PER_APP`) else 429 `PREVIEW_LIMIT` — bounds the
route-table rebuild fan-out (P1) and preview spend concentration.

## Failure modes

| Case | Behavior |
|---|---|
| Parent app doesn't exist | 404 NOT_FOUND |
| Preview slug collides | 409 (treated as deployed app name conflict) |
| TTL expired at boot | reaped on first reaper scan after LoadState |
| Drain drain < 0 or > 300s | clamped to bound |
| Preview deploy of preview | 400 VALIDATION (no nested previews) |

## Tests (test-plan: preview reaper, hierarchical cap, ceiling/storm bound)

- reaper with fake ticker: preview expires → halted → deleted; restart
  rebuilds from persisted meta (reap past-due on boot).
- aggregate cap: preview spend breaches parent cap → preview halted,
  parent route untouched.
- ceiling: preview budget registers at 10% of parent cap / `max_usd`
  override; storm bound 429 on 5th preview.
- preview inherits parent source_ref when none given; nested preview
  rejected.

## Explicitly not in scope

- PR-triggered previews (EXP-F webhook → same /v1/preview endpoint).
- Preview DB seeding/copying (source_ref covers code; data is the app's).
- Multi-node placement (scheduling doesn't exist).
