# SmallCloud Deferred Backlog (`TODOS.md`)

## Completed
- [x] **TODO-1: Streaming `io.Copy` + `io.TeeReader` in `StorageManager.SyncWAL` and `Restore`** — Implemented in `daemon/storage.go` with bounded-buffer streaming and `.sha256` verification before `os.Rename`.
- [x] **TODO-2: Automated Monthly Billing-Cycle Rollover (`BudgetTracker`)** — Implemented `BillingMonth`, `MonthlyArchive`, `RolloverIfNewMonth`, and `RolloverAll` in `daemon/budget.go`.
- [x] **TODO-3: Embedded Operator Web UI** — Serve a lightweight operator dashboard from the daemon for inspecting app health, budget burn, and recent deployments.
- [x] **TODO-4: Signed Budget Webhooks** — Deliver HMAC-SHA256 signed webhook payloads when apps cross `alert_at_pct` or trigger `hard_stop`.
- [x] **TODO-5: Local Snapshot Pruning** — Add retention policies and automated pruning for historical local WAL snapshots.

## Completed (Wave 6)
- [x] **TODO-6: Org-Level Aggregate Quotas** — Enforce org-level aggregate spend quotas with soft/hard rollup across apps.
- [x] **TODO-7: Release Artifact Signing** — Sign release artifacts and generate checksum attestations.
- [x] **TODO-8: Canary Traffic Weighting** — Support weighted traffic splitting (`X%` Blue / `Y%` Green) during deployments.

## Completed (Wave 7)
- [x] **TODO-9: Multi-Region SQLite Read Replicas** — Stream Litestream WAL snapshots to read-only edge replicas with sub-second lag bounds.
- [x] **TODO-10: WireGuard Mesh Control-Plane Tunneling** — Establish encrypted peer-to-peer tunnels between control-plane daemon and remote worker nodes.
- [x] **TODO-11: GitHub Webhook Git-Push Deployments** — Implemented HMAC-SHA256 webhook signature verification (`VerifyGitHubSignature`) and push event parsing (`ParseGitHubPushEvent`) in `daemon/gitops.go`.

## Deferred (CEO next-wave review, 2026-11-28)
- [x] **TODO-12 (P1): Auth-gate `/`, `/ui`, `/metrics`** — Done: all routes now require the API token when `SMALLCLOUD_API_TOKEN` is set; `/healthz`, `/readyz`, and `/webhooks/github` (HMAC-verified) stay public. Bearer and HTTP Basic (token as password) both accepted so browsers can log into the UI and Prometheus can scrape `/metrics`. See ADR-004.
- [x] **TODO-13 (P3): `smallcloud open`** — `smallcloud open [dir] [--print]` opens `https://<app.domain>` via `open`/`xdg-open`/`rundll32`.
- [x] **TODO-14 (P3): `smallcloud costs`** — per-app spend lines + org rollups (metered estimate); works against local state or a remote daemon.
- [x] **TODO-15 (P3): `smallcloud.toml` JSON Schema + `config lint`** — `smallcloud config schema` prints the embedded schema (`cli/assets/smallcloud.schema.json`) for editor wiring; `config lint [dir]` validates.
- [x] **TODO-16 (P3): Shell completions** — `smallcloud completion <bash|zsh|fish>` prints static completion scripts.
- [x] **TODO-17 (P3): Named deploy stages** — `==> package`, `==> release <id>`, `==> save-state`, `==> done` on stderr so stdout stays pure JSON.
- [x] **TODO-18 (P3): Auto `.env.example` from `[env]`** — `deploy` emits `<dir>/.env.example` with sorted keys and blanked values (never real secrets).
