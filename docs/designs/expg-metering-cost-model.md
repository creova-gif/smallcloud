# EXP-G: Metering + Cost Model — Phase 1 Design

Status: approved-for-implementation
Source: `docs/superpowers/plans/2026-11-28-smallcloud-next-wave.md` EXP-G + delegated obligations
Phase: 1 (wedge), follows EXP-A

## Obligations bound by this doc

| Obligation | Decision |
|---|---|
| Metering data path (daemon-owned, not caller-supplied) | `daemon/metering.go`: bounded ticker aggregates **runtime-hours per running app** and feeds `BudgetTracker` itself |
| Signal source | Daemon-derived runtime-hours — the daemon already knows every Start/Stop/Running transition; **zero new infra**. Caddy access-log request metering is the named follow-on (needs `log` emit + cursor tailer); the aggregator takes a `UsageSource` seam so the source is pluggable |
| Deprecate caller-supplied `delta_usd` (F5) | `/v1/meter` `delta_usd` survives ONLY as operator manual adjustment: audit-tagged `meter_manual`, bounded ±$1000, still counts toward the cap. It is NOT the metering path |
| Cap-raising guard | `max_monthly_usd` via `/v1/meter` is cap management, not metering — unchanged, audit already records budget changes |
| Rollover authority (F4) | `/v1/rollover` caller timestamps can no longer force a premature period reset: `ts` may not exceed the server's current month unless `force: true`, which audits `rollover_forced` |
| Freshness bound + declared mode (A8) | `lastMeterTick` tracked on the daemon; staleness bound 5min. **Declared mode: fail-open + alarm** — `metering_stale` audit event; halting production on a metering outage is worse than recording spend late. Breaker still applies to recorded spend |
| Cost model | Rate card: `SMALLCLOUD_USD_PER_APP_HOUR`, default `5.00/720 ≈ $0.006944` — one always-on app ≈ $5/mo (PROJECT_SPEC price point). Standby releases are not billed in v1 |
| Cardinality bound (P2) | Per-app pending ledger (bounded by app count); flush to `RecordSpend` only when pending ≥ $0.01 OR 15min elapsed — no per-tick state write |
| Hierarchical preview accounting | Deferred to EXP-D (previews count toward parent cap — the seam is `RecordSpend` on the same org/app) |

## Contracts

```
MeterLoop(d, {interval=60s, rateUSDPerHour=env, flushThreshold=$0.01, flushAfter=15m})
  tick: for each route in SnapshotRoutes():
    skip halted; runtime.Running(active) == true → pending[app] += rate × interval/1h
    if pending ≥ threshold || age ≥ flushAfter → RecordSpend(app, pending) + audit meter_tick
```

Rollover request: `{timestamp?, force?}` — `timestamp` in a future month ⇒
`409 ROLLOVER_PREMATURE` unless `force`; `force` writes `rollover_forced` audit.

`GET /v1/status` gains `metering_stale: bool` when `now - lastMeterTick > 5m`.

## Sequencing

1. `daemon/metering.go` — loop + pending ledger + `UsageSource` seam
2. `daemon/server.go` — rollover guard + `metering_stale` on status + `meter_manual` audit
3. `cli/cli.go` — `rollover --force` passthrough flag (needed to reach force)
4. Tests: fake-clock tick → RecordSpend called; flush threshold; stale flag; rollover-premature 409 vs force; manual adjustment audit
5. `gofmt`, `go vet ./...`, `go test -race ./...`

## Out of scope (Phase 1)

- Request-count metering (Caddy access logs) — follow-on via `UsageSource`
- Per-tenant rate cards, invoicing, Stripe — EXP-B
- Preview-hierarchy accounting — EXP-D
