# Early Traction Plan — smallcloud

Status: plan, not results. No customers, testimonials, or metrics are claimed
anywhere in repo or site. This document defines the motion; evidence accrues
in `docs/strategy/moat-register.yaml` as it happens.

## Ideal customer profile

- **Who**: solo founder / indie hacker / small team (1–5) shipping a
  micro-SaaS or internal tool at roughly 1k–100k req/day.
- **Pain**: cloud bills that scale unpredictably; Kubernetes is overkill;
  PaaS platforms (Railway/Render/Fly) are hosted-only and usage-billed.
- **Why smallcloud wins for them**: hard monthly cap enforced by the
  platform itself, self-hostable on a $10 VPS, deploy from git push or an
  AI coding agent via MCP, data exportable at any time.
- **Not the customer (yet)**: teams needing multi-region HA, regulated
  workloads, or GPU — those are documented non-goals.

## Initial segment & use cases

1. **Indie hackers with surprise-bill trauma** — the budget cap is the
   wedge. Lead with `/budget` page and the circuit-breaker story.
2. **AI-coding builders** — agents that deploy via MCP/CLI. Lead with the
   agent surface (`agent/`, `smallcloud mcp`) — this segment is growing and
   underserved by hosted-only competitors.
3. **Self-hosting-curious teams** leaving Vercel/Railway over cost or data
   control — the export bundle (SWITCH-03) is the trust artifact.

## Positioning

"The PaaS that can't surprise you." Self-hosted, MIT, hard caps, agent-first.
Never claim uptime or customers we don't have — the security page's
"what we haven't finished" stance is the brand.

## Channels (ranked by fit)

1. **GitHub organic** — repo is the product; SEO now unblocked (sitemap,
   OG cards, JSON-LD shipped). Show HN / r/selfhosted / r/indiehackers when
   a real deploy story exists.
2. **Agent ecosystem** — MCP server listing, agent-framework docs; the
   "deploy from your coding agent" story is genuinely differentiated.
3. **Comparison/content** — honest "vs Railway/Render" pages only after
   real usage data exists to cite.
4. **Direct outreach** — 10–20 design partners from the ICP; offer setup
   help in exchange for feedback + permission to cite.

## Pilot program

- Recruit 5–10 design partners.
- Each gets: assisted self-host install (staging CP or their VPS), one real
  app migrated or launched, weekly feedback channel.
- Success = partner keeps an app running on smallcloud for 30 days and can
  describe the budget cap unprompted.

## Metrics to instrument (when real)

- Activation: first successful `smallcloud deploy` (CLI or MCP) per account.
- Retention: apps still deployed + metering events at day 7/30.
- Revenue (hosted): orgs past `active` subscription (COMP-02 webhook path
  already records this — Stripe is system of record).
- Trust artifacts: exports completed, drills run (already logged in moat
  register evidence).

## Explicit non-goals for traction

- No paid acquisition, no invented logos/testimonials, no fake waitlist
  counts. The site stays honest; traction comes from the product being
  reproducibly good (`e2e-smoke`, public benchmarks in README).
