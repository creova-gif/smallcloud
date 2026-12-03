# SmallCloud — Observability UX

**Classification:** Approved design
**Paper reference:** `14 / Observability` (p-F-0)

## Surface
Dark ops surface (forest/pine) — the one place heavy color density is allowed, because operators are scanning for signal.

## Layout
Metric tiles (req/s, p95, error rate, spend today) with sparkline bars + live log stream + alert cards + 30-day uptime strip + deploy timeline.

## Alert card anatomy
Severity border · what fired · where (app + release + path) · current vs threshold · the action that resolves it. No "something is wrong" alerts without a next step.

## Log semantics
Level word + glyph, colored: route azure · health mint · 5xx/warn amber · alert red · budget amber · action azure. Timestamps mono, muted.

## Conventions borrowed
Grafana/Prometheus visual conventions (which operators already know) — no novel chart types for critical signals.
