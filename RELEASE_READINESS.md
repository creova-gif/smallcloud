# RELEASE_READINESS — smallcloud

Assessment date: 2026-12-28 · `main` @ `76c0551`
Supersedes/extends `docs/commercial/RELEASE_READINESS.md` (2026-11 audit)
with current evidence. That doc remains the detailed feature matrix.

## Gate status

| Gate | Status | Evidence / blocker |
|---|---|---|
| 1 Product completeness | ✅ Pass | No fake/hardcoded production paths (PRODUCT_AUDIT §sweep). Core workflows verified by `scripts/e2e-smoke` (16 steps) + `go test -race` |
| 2 Architecture | ✅ Pass | `PRODUCT_ARCHITECTURE.md`; 17 ADRs; OpenAPI drift test; honest degraded states |
| 3 Brand | ✅ Pass | Paper kit complete; console/site at artboard fidelity; audit in `DESIGN_SYSTEM_AUDIT.md` |
| 4 UI/UX | ✅ Pass | Console + site at Paper artboard fidelity; formal a11y pass done — `sage-ink` AA contrast token added to kit, 23 console controls labelled, keyboard operability for app rows, dialog/listbox semantics, focus-visible ring, footer heading fix |
| 5 Marketing | ✅ Pass | Site live with real positioning/pricing/docs; SEO/social metadata + sitemap/robots shipped (G1); honest early-traction plan at `docs/commercial/EARLY_TRACTION.md` |
| 6 Repository | ✅ Pass | README/CONTRIBUTING/SECURITY/CHANGELOG/ADRs/OpenAPI/CI+release workflows/PR template all present; this directive's 5 docs added |
| 7 Quality | ✅ Pass | `go vet ./... && go test -race -count=1 ./...` is the repo gate (CLAUDE.md); 432+ tests; fuzz + race coverage in daemon |
| 8 Release | 🟡 Partial | v0.3.0 tagged; release.yml signs artifacts; staging env live-verified incl. Stripe test checkout. Blocked: prod deploy (GCP billing), first paying org |

## External dependencies (exact next actions)

| Dependency | Needed for | Next action |
|---|---|---|
| GCP billing account | SCALE-05/PROC-01 measurement, prod deploy | Reopen billing → run `deploy/prod/measure.sh` |
| Live Stripe keys + tax/legal | COMP-02 M4 | Swap test keys in `deploy/prod` env; first paying org |
| First external GitHub App install | NET-06 M1 | Install the app on a real repo |
| Real customer usage | SWITCH-03/TRUST-04 M4+ | Onboard design partners; export/drill evidence accumulates |

## Verdict

**Private-beta / design-partner ready today.** Commercial release is one
ops decision away (live Stripe + prod host). The codebase itself has no
known critical defects; remaining gaps are external credentials, market
validation, and the scale items (G7/G8) tracked in
`PRODUCT_COMPLETION_TRACKER.md`.
