# SmallCloud — Budget UX

**Classification:** Approved design
**Paper reference:** `12 / Budget Circuit Breaker` (p-D-0), `14b / Alerts & SLOs` (`20F-0`), `15e / Feature — Budget Protection` (`224-0`)

## The differentiator

Spend is a first-class operational control. The console treats budget like health: always visible, always numeric, always consequential.

## Visibility rules

- Every app row/card shows metered spend vs cap — never hidden behind a tab.
- Org budget badge lives in the topbar, amber at ≥80%.
- Nav "Budget" carries a warning count badge.
- Mobile (`10d`) keeps spend visible as its own screen.

## Gauge anatomy

Linear gauge with fill + two markers: **warn (80%)** and **cap (100%)**. Label shows `$ used / $ cap` and projected end-of-month figure. All amounts labeled **metered** — e.g. `$18.42 / $30.00` with "metered SmallCloud runtime spend".

## The metering disclaimer (mandatory)

Every surface that shows a dollar figure carries the disclaimer on first mention:

> Metered SmallCloud runtime spend. Third-party provider invoices are not included.

It appears on the gauge, app rows, the spend chart, the firing alert, marketing (`15e`), and mobile. The product never claims to see provider invoices — it can't.

## Lifecycle (8 steps)

spend accrues → 80% warn (badge + toast + email/webhook, repeats daily) → 100% cap → **halt** (route removed, container stops, metering ends) → owner notified → authorized raise (type-to-confirm) → resume → monthly reset.

## Halt is honest

The halt state explicitly frames the availability tradeoff: "traffic stopped at your cap — this is the guarantee working, not an outage." Resume paths: raise cap, or wait for monthly reset. There is **no disable-cap control anywhere** — the hard cap is the product promise (`15e`: "the cap is a promise, not a warning").

## Alert integration (`14b`)

- "Spend ≥ 80% of cap" is a first-class alert rule (email + webhook channels).
- Firing card shows current ratio (`$6.40 / $8.00`, 80%), time firing, and two actions: **Silence 24h** and **Raise cap →**.
- Silencing never disables metering — it only quiets the notification.

## Guardrails

- Cap raise requires typing the new amount + confirm — no slider-into-more-spend.
- Preview apps share the parent cap (open question logged in handoff).
- No punitive copy, no dark patterns toward higher spend.
- Open question: what counts toward the cap (egress? CPU-hrs? proxy metering?) — flagged in `SMALLCLOUD_DESIGN_HANDOFF.md`.
