# EXP-G2: Request Metering — Caddy Access Logs via `UsageSource`

Status: approved-for-implementation
Source: `docs/designs/expg-metering-cost-model.md` named follow-on
("Request-count metering (Caddy access logs) — follow-on via `UsageSource`").
Phase: post-wave follow-on; EXP-G Phase 1 shipped without the seam it
promised (`meterTick` hardcodes the runtime-hours source).

## Obligations

| Obligation | Decision |
|---|---|
| Pluggable signal source | `UsageSource` interface: `Sample(ctx, routes) []UsageDelta`. The loop iterates sources, prices counter deltas into USD, feeds the existing pending-ledger → `RecordSpend` path unchanged |
| Runtime-hours | Extracted into `runtimeSource` — identical semantics to today's inline loop (Running releases only, halted skipped — the route list check stays the source of truth) |
| Request/egress metering | `accessLogSource` tails per-site Caddy access logs: `SMALLCLOUD_CADDY_ACCESS_LOG_DIR=<dir>` → every rendered site block gets `log { output file <dir>/<domain>.access.log format json }`. Per-site files (not one shared file) — separate Caddy writers can't interleave, rotation is per-file |
| Pricing | `RateUSDPerMReq` (env `SMALLCLOUD_USD_PER_MREQ`, default 0.10 — $0.10 per million requests) and `RateUSDPerGB` (env `SMALLCLOUD_USD_PER_GB`, default 0.10 — per GiB egress). Deliberately small: the $5/app-mo breaker still rests on runtime-hours; request metering adds real signal + demand visibility |
| Visibility | `meterLedger` accumulates per-app `requests`/`bytes_out` counters → `AppStatus.Usage` (since-boot diagnostic counters, labeled as such; billing truth stays the `AppBudgetState` monthly archive) |
| Double-count safety | First sight of a log file → seek to END, never meter history (restart can't re-bill a month of logs). Files created during runtime lose ≤1 tick of lines — bounded undercount, honest |
| Failure mode | Missing/unreadable log file → empty deltas, not an error (no requests ⇒ maybe no file yet). Malformed lines skipped. Per-sample read bounded at 4 MiB/file; overflow skipped with offset advanced (bounded work beats completeness — the breaker is the contract, not the log) |
| Truncation/rotation | File size < recorded offset → offset resets to 0 (rotated file restarts fresh) |

## Contracts

```go
type UsageDelta struct {
    OrgID, AppName string
    Requests       int64
    BytesOut       int64
    RuntimeHours   float64
}

type UsageSource interface {
    Sample(ctx context.Context, routes []RouteEntry) []UsageDelta
}
```

`meterTick`: `routes := SnapshotRoutes()`; for each source, price each delta
(`RuntimeHours*RateUSDPerHour + Requests*RateUSDPerMReq/1e6 +
BytesOut*RateUSDPerGB/2^30`) into `pending`, accumulate counters, flush on the
existing threshold/age bounds → `RecordSpend` + `meter_tick` audit (detail now
carries the counter breakdown).

`AccessLogParser` (pure, testable): Caddy JSON line →
`{host, bytes}`; host→tenant resolution via a `map[domain]tenantKey` built
from the route snapshot each sample (cheap; domain churn is route-churn).

Daemon wiring: serve mode reads `SMALLCLOUD_CADDY_ACCESS_LOG_DIR`; when set,
`d.EnableRequestMetering(dir)` (a) registers `accessLogSource` into
`d.usageSources`, (b) gives the router the dir so subsequent renders emit the
`log` directive, (c) triggers one re-apply so existing routes start logging
without waiting for the next deploy.

## Sequencing

1. `daemon/metering.go` — `UsageSource`/`UsageDelta`, `runtimeSource`, loop rewrite, new rates, ledger counters
2. `daemon/accesslog.go` — `accessLogSource` + parser + offset/truncation logic
3. `daemon/proxy.go` — `SetAccessLogDir` + `log` directive in `RenderCaddyfile` + `Reapply()`
4. `daemon/daemon.go` — `usageSources` field, `EnableRequestMetering`, `AppStatus.Usage`
5. `cli/cli.go` — env wiring in serve mode
6. Tests: parser unit; tailer (fixture file, append, truncate, first-sight-seek-end); loop with fake source; rendered Caddyfile carries `log` when dir set; enable→re-apply
7. `gofmt`, `go vet ./...`, `go test -race ./...`

## Out of scope

- Response-time/p95 extraction from the log lines (deltas carry req+bytes only)
- Per-status-code pricing, bot filtering
- CP-side rollup of request counters (metering events already flow up as USD)
