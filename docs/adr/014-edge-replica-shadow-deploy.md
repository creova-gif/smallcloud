# ADR-014: Edge read replicas P3a — CP-driven shadow replica placement

- **Status:** Accepted
- **Owner:** Justin Mafie

## Context

Edge read replicas P1/P2 run the restore loop + RO container on the
*same* daemon as the primary. P3 (docs/designs/edge-read-replicas.md)
aims for CP-driven placement of replicas on *other* daemons. The
blocking question: a remote replica needs the app's source, env, and
image — all of which today exist only on the primary daemon, inside
`deployWithSourceNS` which is inseparable from route registration,
budget, and app metadata.

## Decision

**Shadow deploy primitive + deploy-spec relay.** A replica node runs
a routeless twin of the app: same build inputs, container started
with the restored DB mounted `:ro` and `SC_READ_REPLICA=1`, no Caddy
route, no budget registration, no domain claim.

Pipeline:

1. **Primary reports replica wants.** Daemons already resync repo
   bindings to CP; a parallel report carries `{app, read_replicas,
   replica_url, repo, commit_sha}` per app (from `AppMeta`, which
   gains `CommitSHA` for gitops deploys). CP stores
   `replica_wants[org/app]`.
2. **CP auto-assigns.** `LinkedDaemon.Capabilities` gains
   `edge_reads` (self-asserted on the assignments poll, bounded like
   `repoClaims`). For each want whose placement daemon differs from
   an eligible daemon, CP writes `replica_assignments[org/app@daemon]`
   carrying `{repo, sha, replica_url, managed_bucket}` — managed
   bucket only in v1 (CP holds those creds; BYO replica_url deferred).
3. **Edge daemon polls** `GET /v1/daemons/replica-assignments`
   (daemon-authed, same pattern as `/v1/daemons/github-token`),
   reports per-assignment status `{state, lag_seconds}` back in the
   poll params. CP stores lag for console/placement surfaces.
4. **Source.** Gitops apps only in v1: edge fetches the exact pushed
   SHA via `FetchTarball` + `TokenSource` (CP-vended App token or
   PAT), then `StageGitHubUpload`. Non-gitops apps report
   `no_source` — tar-upload deploys have no fetchable ref.
5. **Env.** `GET /v1/internal/deploy-spec` on the primary daemon
   (token-authed) returns the deploy-shaped config reconstructed
   from `AppMeta`; CP relays it to the edge daemon inside the
   shadow-deploy tunnel task. Secrets transit CP memory only —
   identical exposure to a normal deploy relay; nothing new at rest.
6. **Execution.** `DeployShadow(cfg, releaseID, sourceRef)` reuses
   the build + `rt.Start` path with `SQLiteReadOnly`, `-ro` release
   suffix, `SC_READ_REPLICA=1`, then `EdgeReplicaSupervisor.Start`
   for the restore loop. No router, no `appMeta` routable entry —
   shadow apps get a `shadow` marker in meta so status is honest.

Traffic steering (DNS/geo or CP proxy) is explicitly **not** in
P3a — the edge replica is reachable for validation and its lag feeds
the existing lag-guard model; cross-node GET/HEAD split is a later
phase per the design doc.

## Alternatives Considered

- **Multi-placement deploys** (app is first-class on N daemons):
  cleaner long-term but changes the placement model, billing, and
  route ownership — rejected as premature; shadow keeps single
  placement truth.
- **CP stores deploy payloads at rest**: simpler relay, but puts
  sealed env secrets in `cp_state` — rejected; deploy-spec relay
  keeps the existing "CP sees secrets transiently" posture.
- **Daemon→daemon source push**: no such channel exists; tunnel is
  CP-mediated pull. Rejected.

## Consequences & Failure Modes

| Case | Behavior |
|---|---|
| App not gitops-deployed | assignment reports `no_source`; skipped honestly |
| Edge lacks forge creds for repo | fetch fails → `error` state, audited, retried next poll |
| Primary offline when edge needs deploy-spec | edge retries; assignment stays `pending` |
| Replica URL is BYO (non-managed) | not auto-assigned in v1 |
| Edge daemon also primary for app | excluded — local replica path already covers it |
| Shadow app env drift vs primary | deploy-spec is fetched per (re)deploy; redeploys propagate |
| Split brain | impossible — shadow is read-only by construction; promotion is P3b's fenced problem |
