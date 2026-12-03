# SmallCloud — Launch Kit

**Classification:** Ready for launch prep
**Paper reference:** `17 / Social & Launch` (`IG-0`, p-I-0)
**Voice rule:** lead with the spend cap, not "easy deploys". Show the halt state, not just happy paths. No benchmark numbers we haven't run.

## Asset map (all exported, verified)

| Asset | SVG | PNG | Size | Use |
|---|---|---|---|---|
| Primary mark | `svg/logo-mark.svg` | `png/logo-mark-{32,64,256,512,1024}.png` | square | App chrome, avatars |
| Small mark (boldened) | `svg/logo-mark-small.svg` | — | <32px | Favicon, tiny contexts — only this variant ships at 16px |
| Mono mark | `svg/logo-mark-mono.svg` | — | square | Diagrams, dark surfaces |
| Lockup dark | `svg/logo-lockup-dark.svg` | `png/logo-lockup-dark-560.png` | 560×160 | Light surfaces, README |
| Lockup light | `svg/logo-lockup-light.svg` | `png/logo-lockup-light-560.png` | 560×160 | Dark surfaces |
| App icon | `svg/app-icon.svg` | `png/app-icon-{192,512,1024}.png`, `png/apple-touch-icon-180.png` | square | Installers, stores, PWA |
| Favicon | `favicon/favicon.svg` | `favicon/favicon-{16,32}.png` | 16/32 | Browser chrome |
| OG image | `svg/og-image.svg` | `png/og-image-1200x630.png` | 1200×630 | Link unfurls |
| GitHub banner | `svg/github-banner.svg` | `png/github-banner-1280x320.png` | 1280×320 | Repo social preview |
| Avatar | `svg/avatar-social.svg` | `png/avatar-social-400.png` | 400×400 | Social profiles (mark only, circle-safe) |

## OG images per surface

| Surface | OG variant needed |
|---|---|
| Homepage | `og-image-1200x630.png` ✅ |
| Docs | `og-image-docs-1200x630.png` ✅ ("Four commands. Deploy. Done.") |
| Security & trust | `og-image-security-1200x630.png` ✅ ("Trust, stated. Gaps, listed.") |
| Blog/changelog | per-post OG when blog exists |

Generate variants by copying `svg/og-image.svg`, swapping the headline, re-export at 1200×630.

## Show HN copy (draft)

> **Show HN: SmallCloud — a self-hosted PaaS with a hard monthly spend cap**
>
> I kept getting surprised by cloud bills, so I built the opposite: a small PaaS you run on your own VPS where every app carries a monthly cap you set. At 80% it warns you (email/webhook). At 100% it removes the route and stops the container. No extended credit, no surprise invoice — the cap is a promise, not a warning.
>
> - Single-binary Go daemon, cgroups v2 isolation, Caddy auto-TLS
> - Blue-green and canary deploys with auto-rollback on healthcheck failure
> - SQLite for state — single writer, honest about it
> - `sc init` → `sc deploy` gets you live in ~8 min on a fresh VPS
>
> Honest limits: it's single-node (multi-node scheduling is concept only), spend metering covers SmallCloud runtime only — it can't see your provider invoice — and there's no HA. MIT licensed.

## Product Hunt copy (draft)

- **Tagline:** Your apps. Your infrastructure. Your budget.
- **Description (260c):** SmallCloud is a self-hosted PaaS with a hard monthly spend cap per app. Deploy with four commands, get blue-green/canary releases and auto-TLS, and know exactly when spend stops: at 80% it warns, at 100% traffic halts — no surprise invoice, ever.
- **Gallery:** exported design mockups in `assets/gallery/` — `ph-01-console-overview`, `ph-02-budget-halt` (the differentiator — show it), `ph-03-deploys-canary`, `ph-04-preflight-deploy`. Replace with live-console captures when the app ships.

## Demo clip storyboard (60–90s, terminal → UI)

| Time | Shot | Action |
|---|---|---|
| 0–8s | terminal | `sc init` → detects runtime, names app |
| 8–18s | terminal | `sc deploy` → build log streams, preflight checks tick |
| 18–28s | console | app tile flips to ● LIVE, URL copied, TLS padlock |
| 28–40s | console | set cap $30 → gauge fills, warn marker at 80% |
| 40–55s | console | fast-forward metering → 80% warn badge + toast |
| 55–70s | console | 100% → halt state page — "the guarantee working" |
| 70–80s | console | type-to-confirm raise → traffic resumes |
| 80–90s | end card | mark + "Deploy simply. Spend predictably." + repo URL |

## Checklist before launch

- [x] Logo rasters (all sizes incl. touch icons)
- [x] OG image, GitHub banner, social avatar
- [x] Docs + security OG variants
- [x] Social copy rules + drafts (this doc)
- [x] PH gallery — design-mockup exports in `assets/gallery/` (swap for live shots later)
- [ ] Demo clip recording (storyboard above; needs live app)
- [ ] HN/PH posts — submit when repo is public
