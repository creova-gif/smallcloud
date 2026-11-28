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
- [ ] **TODO-12 (P1): Auth-gate `/`, `/ui`, `/metrics`** — These surfaces are unauthenticated (`server.go:79-85`; bearer middleware gates `/v1/*` only at `:110-122`) and leak every app's name, budget, spend, and halt state. **What:** extend the bearer check (or equivalent) to these routes. **Why:** existing data-leak defect, independent of the next wave. **Effort:** human ~2h / CC ~15min. **Depends on:** none.
- [ ] **TODO-13 (P3): `smallcloud open <app>`** — open the app's URL in a browser. Delight-scan item (~30min).
- [ ] **TODO-14 (P3): `smallcloud costs`** — CLI spend summary. Delight-scan item (~30min); complements the EXP-G dashboard.
- [ ] **TODO-15 (P3): `smallcloud.toml` JSON Schema + `config lint`** — editor validation + a lint subcommand. (~30min)
- [ ] **TODO-16 (P3): Shell completions** — bash/zsh/fish completion output. (~30min)
- [ ] **TODO-17 (P3): Named deploy stages** — progress output naming each stage for humans and agents. (~30min)
- [ ] **TODO-18 (P3): Auto `.env.example` from `[env]`** — emit a documented env template on init/deploy. (~30min)
