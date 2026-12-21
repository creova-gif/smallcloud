# SmallCloud — Marketing Website

**Classification:** Implemented — static site in `cp/site/` (served by the CP at `/`) (approved artboards, p-G-0)
**Paper reference:** `15 / Marketing — Hero` + features, pricing, below-fold, budget-protection, docs, security & trust artboards (p-G-0)

## Hero (built — `cp/site/index.html`)
Nav (mark + Product/Budget control/Self-hosting/Docs/Pricing/GitHub + Get started CTA) → tagline headline "Small infrastructure. Big possibilities." → sub: self-hosted PaaS with a hard monthly spend cap → install command block (real `go install github.com/creova-gif/smallcloud/cli/cmd/smallcloud@latest`, mono, forest panel — no curl|sh installer exists) → honest caveat line (MIT licensed, metered spend only, no unverified claims).

## Site map (implemented in `cp/site/` (served by the CP at `/`))
| Page | Content | Status |
|---|---|---|
| `index.html` | Hero + feature grid + config contract + honest limits + CTA + footer | built |
| `features.html` | Deploys, canary, budgets, storage, observability | built |
| `budget.html` | Cap lifecycle feature page (warn-at-80, halt-at-100) | built |
| `pricing.html` | Free MIT self-hosted; honest "what you actually pay" provider-cost table; hosted tier marked concept-only | built |
| `docs.html` | Real quickstart (`init --template`, `doctor --live`, `deploy`, `status`), doc-card grid, version badge | built |
| `security.html` | In-place controls / in-progress (not promised) / your responsibility | built |
| /compare | vs Coolify, Dokku, Railway, Render (factual, no shade) | planned |
| /changelog | Releases | planned |

## Copy rules
Lead with the spend cap, not "easy deploys". Show the halt state, not just happy paths. No benchmark numbers we haven't run. "Metered estimate" wherever spend appears. Commands shown must be real (`smallcloud`, not `sc`; verified against `cli/cli.go` usage).
