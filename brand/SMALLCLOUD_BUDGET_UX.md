# SmallCloud — Budget UX

**Classification:** Approved design
**Paper reference:** `12 / Budget Circuit Breaker` (p-D-0)

## The differentiator
Spend is a first-class operational control. The console treats budget like health: always visible, always numeric, always consequential.

## Visibility rules
- Every app row/card shows metered spend vs cap — never hidden behind a tab.
- Org budget badge lives in the topbar, amber at ≥80%.
- Nav "Budget" carries a warning count badge.

## Gauge anatomy
Linear gauge with fill + two markers: warn (80%) and cap (100%). Label shows `$ used / $ cap` and projected end-of-month figure. All amounts labeled **metered estimate**.

## Lifecycle (8 steps)
spend accrues → 80% warn (badge + toast + webhook) → 100% cap → **halt** (traffic stops, halt page serves, app container stays up) → owner notified → authorized raise (type-to-confirm) → resume → monthly reset.

## Halt is honest
The halt state explicitly frames the availability tradeoff: "traffic stopped at your cap — this is the guarantee working, not an outage." Resume paths: raise cap, or wait for monthly reset.

## Guardrails
- Cap raise requires typing the new amount + confirm — no slider-into-more-spend.
- Preview apps share the parent cap (open question logged in handoff).
- No punitive copy, no dark patterns toward higher spend.
