---
status: APPROVED
phase: 0
gates: implementation of EXP-0 (T1)
decisions: D10 (include as Phase 0), D14 (tar-upload only), D15 (runtime defect set in scope)
---

# EXP-0 Design: Source Pipeline + Multi-App Route Table + Runtime Defect Set

Phase 0 of the next-wave program (`docs/superpowers/plans/2026-11-28-smallcloud-next-wave.md`).
Everything downstream (EXP-A agent deploys, EXP-D previews, EXP-F webhooks, EXP-G metering)
assumes the daemon can (a) receive code, (b) run N apps concurrently, and (c) survive a crash
without destroying the route table. Today it can do none of the three.

## 0. Verified starting state (receipts)

| Claim | Evidence |
|---|---|
| Deploy transport is config-only | `deployRequest{config, release_id}` → `d.Deploy`, `daemon/server.go:21,213` |
| Deploy builds the daemon's cwd | `AppDir: "."` in `ContainerSpec`, `daemon/daemon.go:351` |
| `/load` replaces the whole Caddy config | `ApplyConfig` POSTs one rendered entry to `/load`, `daemon/proxy.go:36-62`; `RenderCaddyfile(entry, healthPath)` renders a single `RouteEntry`, `proxy.go:373` |
| No HTTP handler persists state | `SaveState` callers are all in `cli/cli.go` (local cmds, serve tick `:467`, shutdown `:490/497`); `daemon.go:793` defines it, no `server.go` caller |
| Container lifecycle unowned | `rt.Stop` exists only at `daemon.go:96` (onHalt), `:364` (swap-failure), `:551/554` (delete). No post-swap stop, no unhalt restart (`:105` ResumeRoute only re-renders), no boot reconcile |
| No-token mode = unauthenticated RCE | `isPublicRoute` (`server.go:137`) only applies when `SMALLCLOUD_API_TOKEN` is set; unset → every route open incl. `POST /v1/deploy` |
| Port allocation is fragile | `upstreamPort = 18000 + seq` (`daemon.go:343`) — seq resets on state loss into collisions with still-running containers |
| Hardened tar primitives exist | `validateTarEntry`/`readBoundedTarEntry`/`writeAtomicFile`, `daemon/backup.go:380-430` |
| State path | `stateDir/state.json`, `cli/cli.go:423`; atomic write+sha256 already used |

## 1. Goals / non-goals

**Goals**
- Remote `smallcloud deploy` ships code: tar-upload transport → per-app build dir → `Deploy` builds it.
- N apps coexist: route ops regenerate the full route table atomically; a failed apply keeps the prior config serving.
- Crash safety: every HTTP mutation persists before responding; boot reconciles containers; ports don't collide.
- Auth floor: never serve unauthenticated on a non-loopback bind.

**Non-goals (deferred)**
- git-clone transport → EXP-F phase (D14); its scheme/host allowlist + private-repo creds are that phase's design items.
- Preview manager, hierarchical budgets, metering → later phases (they consume these seams).
- Mesh/remote transport hardening → EXP-A.

## 2. Wire protocol

### 2.1 Source upload — `PUT /v1/apps/{org}/{app}/source`

New route, mounted **behind the existing middleware chain** (`RateLimiter`, `MaxInFlightMiddleware`, auth — C2 amendment).

```
PUT /v1/apps/{org}/{app}/source?release_id=<id>&sha256=<hex>
Content-Type: application/x-tar
<tar stream>
→ 200 {"source_ref":"sha256:<hex>","build_dir":".smallcloud/builds/<org>/<app>/<sha256>"}
→ 400 SOURCE_INVALID | 413 SOURCE_TOO_LARGE | 409 DOMAIN_CONFLICT (n/a here) | 5xx
```

- Streamed to a temp dir (`os.MkdirTemp` under `stateDir`), never buffered whole in memory.
- **Size cap** `SMALLCLOUD_MAX_UPLOAD_BYTES`, default 512 MiB (A4).
- Entries iterated via **`validateTarEntryExtended`** — fork of `validateTarEntry` that additionally allows `tar.TypeDir`, preserves the header mode on files (mask `0o700`, keeping the exec bit — build contexts need it; `writeAtomicFile`'s hardcoded `0600` is wrong here, C1/F6), and rejects symlinks/links/devices/fifos outright. The backup extract loop is not reused (it whitelists `replica.db`).
- Staged tree → **atomic promote** (`rename`) to `stateDir/builds/<org>/<app>/<sha256>/`. Content-addressed: identical source re-deploys skip the promote; a partial/failed upload can never become a build context (A4).
- GC: keep the live release's tree + last 3 per app; older trees removed on successful deploy.

### 2.2 Deploy — `POST /v1/deploy` (unchanged shape, extended)

```json
{"config": {...}, "release_id": "rel-7", "source_ref": "sha256:<hex>"}
```

- `source_ref` required for daemon-served deploys (remote). Local in-process `d.Deploy` keeps accepting `nil` (builds `appDir` directly — local CLI path).
- Deploy resolves `source_ref → buildDir` and passes it into `ContainerSpec.AppDir` — **this is the actual `AppDir:"."` fix**.
- All triggers funnel through `Daemon.Deploy` (A1): CLI remote path, future webhook/MCP/preview callers call the same entry. No second codepath may construct `ContainerSpec`.

### 2.3 CLI

`smallcloud deploy --remote <addr>` (or `SMALLCLOUD_DAEMON` env):
1. `PackageApp` (local, unchanged) → tar the app dir (respect `.smallcloudignore` if present; follow the existing bundle exclusions).
2. `PUT …/source?sha256=<computed>` → `POST /v1/deploy {config, release_id, source_ref}`.
3. Output contract unchanged (JSON to stdout, stages to stderr — `stage()` from `7611ebe`).

`DaemonClient.Deploy` gains `UploadSource(ctx, org, app, tarReader, sha256)`.

### 2.4 Typed errors

`writeHTTPError` gains a `code` field (C4 — additive to `{error: msg}` shape):
`SOURCE_INVALID`, `SOURCE_TOO_LARGE`, `DOMAIN_CONFLICT`, `SOURCE_NOT_FOUND`,
plus existing statuses unchanged. EXP-A's stable error-code contract builds on this field.

## 3. Route table — `RouteReconciler`

New daemon component owning Caddy config. Single writer; all route-affecting ops (`SwapRoute`, `HaltRoute`, `ResumeRoute`, `Rollback`, `DeleteApp`, canary reconcile) mark it dirty instead of calling `ApplyConfig` directly.

```
mutate route state → reconciler.MarkDirty()
   → (coalesce window 500ms, P1) → reconcile():
       1. derive full managed route set from appMeta + router state (A3 — appMeta is the sole truth; no parallel registry)
       2. domain-collision check (§3.1) → reject batch with DOMAIN_CONFLICT before touching Caddy
       3. GET /config/ → preserve foreign (non-smallcloud) routes
       4. render merged Caddyfile → POST /load, bounded ctx 5s (P4)
       5. success → persist last-good snapshot (stateDir/route-table.last-good.json + rendered caddyfile)
       6. failure → Caddy still serves prior config (atomic /load); audit event; dirty stays set for next op
```

- **Fail-closed guarantee (test contract):** a rejected `/load` leaves the prior config live. Verified per Caddy docs — config replace is atomic.
- `--resume` durability: operators run `caddy run --resume`; on Caddy restart it reloads its last autosaved config — no daemon work needed, documented in ops notes.
- `appMeta` restores before first reconcile (ordering already holds: `LoadState` at `cli.go:424` precedes `ListenAndServe`).

### 3.1 Domain-collision policy (F5)

Routes key on `org/app`; Caddy site blocks key on `domain`. **First claim wins:** `appMeta` gains a `domain → tenantKey` index maintained on every Deploy/appMeta write; a deploy claiming a domain owned by a different `org/app` is rejected `409 DOMAIN_CONFLICT`. Same-owner redeploy is fine. `DeleteApp` frees the claim. This check runs **before** render — two apps can never produce duplicate site addresses in one table.

## 4. Per-mutation persistence (D15a)

`Daemon` gains `statePath` (injected at construction in serve mode) and one internal
`persistLocked()` → `SaveState(statePath)` called **before the handler writes its response**,
inside the tenant lock where one is held. Mutation points (enumerated, not scattered):

`Deploy` (appMeta + router + budget register), `DeleteApp`, `handleMeter`/`RecordSpend`,
`RolloverAll` callers, halt/unhalt transitions, canary/rollback route mutations.

Rationale: today a crash between hourly ticks restores stale `appMeta` → reconciler derives an
empty/partial table → next `/load` wipes every route for real. Per-mutation persist makes the
route-table derivation trustworthy (F2). `SaveState` is already atomic (write+rename+sha256);
cost is a small JSON write per mutation — acceptable at this scale (bounded by MaxApps).

## 5. Container lifecycle ownership (D15b)

All lifecycle decisions live in `Daemon` + `ContainerRuntime` (the existing port).

- **Post-swap reap:** after a successful `SwapRoute`, stop the release that just left *standby* — i.e., cap at 2 containers per app (active + standby as the rollback target); anything older is stopped. Fixes the leak without killing instant rollback (F3 note: naive fix would break rollback).
- **Unhalt restart:** `onUnhalt`/`ResumeRoute` must restart the active release's container (it was stopped by `onHalt`) before the route goes live — today it re-renders a route to a dead upstream → 502s. If restart fails, stay halted + audit.
- **Boot reconcile:** after `LoadState`, walk restored routes → `rt.EnsureRunning(active release)` per app (runtime checks container by label; restart if missing). Covers `--rm` + no-restart-policy reality: daemon/host restart otherwise leaves routes proxying to corpses.
- **`ContainerRuntime` gains:** `EnsureRunning(ctx, spec) (upstream, error)` — NoopRuntime returns the spec'd upstream; DockerRuntime inspects-by-label then starts if absent.

### 5.1 Port allocator (F10)

Replace `upstreamPort = 18000 + seq` with a persisted allocator:

```
state.port_alloc: {org/app → port}  persisted with SaveState
allocate: lowest free in 18000–18999 not in the map and not listening on the host
release: DeleteApp frees the port
boot: re-validate entries against docker ps labels before use; conflicts re-allocate
```

State loss can no longer collide with running containers (map is persisted; host probe is the backstop).

## 6. Fail-closed bind (D15c)

In `ServeWithContext` before `ListenAndServe`:

- `SMALLCLOUD_API_TOKEN` set → current behavior (`isPublicRoute` gate).
- unset + bind is loopback (`127.0.0.1`/`::1`) → generate 32-byte random token, print **once** to stderr (`generated SMALLCLOUD_API_TOKEN=… — set it in your env`), use it. Preserves local-dev usability while never serving unauthenticated.
- unset + non-loopback bind → refuse startup with a fatal error naming the fix.

The gap this closes: today unset token = every route open, and `POST /v1/deploy` is unauthenticated code execution.

## 7. Build dir → `Deploy` path

```
PUT source → staged → promote → builds/<org>/<app>/<sha>/
                                     │ source_ref
                                     ▼
POST /v1/deploy {config, release_id, source_ref}
                                     ▼
Daemon.Deploy: validate → budget → cgroups → appMeta(+domain claim, persist)
             → resolve source_ref → buildDir (404 SOURCE_NOT_FOUND if absent)
             → port allocator → rt.Start(AppDir=buildDir) → SwapRoute → persist
             → reconcile (dirty) → post-swap reap old containers → persist
```

## 8. Artifact store / build cache (P3, P5)

- Content-addressed `builds/` tree is the artifact store v1 — identical trees dedup automatically (delta deploys upload ~nothing new when tar sha matches → cheap repeat deploys, prerequisite for <30s previews).
- The <30s preview target additionally needs layer caching inside `docker build` — named requirement: builds run with a persistent `DOCKER_BUILDKIT` cache mount (`stateDir/build-cache/`); EXP-D's design doc owns the preview-time budget verification.
- Upload-size note (P3): delta upload / shallow-fetch options stay open — the `source_ref` seam already supports them.

## 9. Security notes

- Caddy admin endpoint stays loopback/unix-permissioned (A5); design doc for EXP-B re-evaluates when tenancy lands.
- Tar extraction: dirs allowed, **symlinks and hardlinks rejected** (C1) — no filesystem escape, no link-based overwrite of build context.
- Upload route inherits rate limit + in-flight cap + token auth; size cap is enforced while streaming (connection cut at cap, `413`).
- `source_ref` resolution is confined to `builds/` — path components come from validated slugs + hex digest, no traversal.

## 10. Tests (from Section 3 test plan + D15 additions)

| Test | File | Asserts |
|---|---|---|
| Source upload: stage→atomic, oversize + traversal + symlink reject, exec-bit preserved | `daemon/source_test.go` | partial upload ≠ build context; `..`/abs/link rejected; `0755` survives |
| Route table: N apps + vhost coexist; failed `/load` keeps prior config | `daemon/proxy_test.go` (extend) | full-table render; fail-closed apply; foreign routes preserved |
| Domain collision | `daemon/proxy_test.go` or `daemon_test.go` | second app claiming taken domain → DOMAIN_CONFLICT; delete frees claim |
| Deploy with buildDir | `daemon/daemon_test.go` (extend) | `spec.AppDir` = resolved build dir |
| Per-mutation persistence | `daemon/daemon_test.go` | deploy/meter/delete write state.json before response; kill-restart preserves appMeta |
| Lifecycle: post-swap reap; unhalt restarts; boot reconcile | `daemon/daemon_test.go` | old containers stopped beyond standby; unhalt → running upstream; restart after LoadState |
| Port allocator | `daemon/daemon_test.go` | persisted allocation survives restart; no collision w/ running container |
| Fail-closed bind | `cli/cli_test.go` or `daemon/server_test.go` | non-loopback + no token → refuse; loopback + no token → generated token gates routes |
| Two apps coexist after sequential remote deploys | `cli/e2e_test.go` (extend) | both routes serve post-deploy [E2E] |
| Failed `/load` E2E | `cli/e2e_test.go` | rejected config leaves prior config serving [E2E] |

## 11. File touch list

- `daemon/source.go` (new): upload staging, extended tar validation, artifact store, GC.
- `daemon/reconcile.go` (new): RouteReconciler, last-good snapshot, coalescing, domain index.
- `daemon/ports.go` (new): persisted port allocator.
- `daemon/daemon.go`: `persistLocked`, `source_ref` resolution, `AppDir` fix, post-swap reap, unhalt restart, boot reconcile, `EnsureRunning` call sites.
- `daemon/runtime.go`: `EnsureRunning` on the interface + impls.
- `daemon/server.go`: `PUT /v1/apps/{org}/{app}/source` route, `source_ref` in `deployRequest`, `code` in `writeHTTPError`, handler→persist wiring.
- `daemon/proxy.go`: full-table render (replaces single-entry `RenderCaddyfile` usage), foreign-route merge.
- `cli/cli.go`: remote deploy path (PUT + POST), fail-closed bind logic in `ServeWithContext`.
- `cli/client.go`: `UploadSource`, `source_ref` in deploy call.
- `pkg/config/config.go`: build-context fields if needed (TBD — likely none).

## 12. Acceptance criteria

1. `smallcloud deploy` against a remote daemon produces a running app serving the pushed code (not the daemon's cwd).
2. Two apps coexist after sequential deploys — both routes serve.
3. A rejected `/load` leaves the prior config serving (fail-closed).
4. `kill -9` the daemon mid-sequence → restart → routes and apps fully restored; no containers left proxying to corpses.
5. A second app claiming a taken domain is rejected `409 DOMAIN_CONFLICT`.
6. Non-loopback bind without `SMALLCLOUD_API_TOKEN` refuses to start; loopback generates + prints a token once.
7. Repeat deploy of unchanged source skips the promote (content-addressed).

## 13. Sequencing inside Phase 0

1. Tar upload + artifact store (`daemon/source.go`, route, client) — independently mergeable.
2. `AppDir` resolution + single Deploy funnel — depends on 1.
3. Per-mutation persistence — small, unblocks everything else landing safely.
4. RouteReconciler + full-table + domain index + coalescing — depends on 3 (truth source must be trustworthy).
5. Lifecycle ownership (reap, unhalt, boot reconcile) + port allocator.
6. Fail-closed bind — independent, can land first if convenient.
7. Tests per §10, then `go test -race ./...`.

## 14. Open items for implementation

- Coalescing window constant (start 500ms) and `/load` timeout (start 5s) — tune under the preview-storm test.
- `.smallcloudignore` semantics (follow `.dockerignore` if present as a reasonable default).
- Whether `GET /config/` merge needs a marker tag on smallcloud-managed routes (so foreign routes are identifiable) — decide at implementation with a fixture Caddy.
- ADR: this doc is the design record; if implementation deviates materially (e.g., merge strategy), file `docs/adr/006-*` (005 reserved for EXP-B tenancy, T6).
