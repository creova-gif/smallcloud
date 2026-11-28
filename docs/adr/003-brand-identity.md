# ADR 003 — Brand Identity & Design System Direction

## Status
Accepted

## Context
SmallCloud needed an end-to-end identity (name lockup, mark, palette, type, product UI language) that signals "simple, cost-controlled infrastructure" rather than a managed-cloud clone.

## Decision
- **Creative Direction A — "Cloud Minimalism"** selected (alpine/botanical: forest ink, mint accent, sage neutrals). Direction B (Infrastructure Precision) retained as accent DNA inside A; Direction C (warm editorial amber + serif wordmark) rejected on category-signal grounds.
- **Logo mark — "The Cap":** a container beneath a ceiling line, encoding the budget circuit breaker; boldened variant below 32px.
- **Type:** Space Grotesk (display), Inter (UI), JetBrains Mono (labels/metrics), Instrument Serif (editorial accent only).
- **Tokens:** 82 design tokens in Tailwind-style namespaces with raw→semantic aliasing; source of truth `brand/SMALLCLOUD_DESIGN_TOKENS.json`.
- **Workspace:** Paper file `01M8HPGJS1WXFXV2BH9X1C4AHA`, 21 pages, all native editable elements.

## Consequences
- Product UI, marketing, CLI copy, and social assets share one vocabulary and palette.
- Status is never conveyed by color alone (glyph + word + tint/deep pair) — a standing a11y constraint.
- Claims discipline: no "30s deploy", no "zero downtime", spend figures are labeled metered estimates.
- Raster assets regenerate from `brand/assets/svg/` via cairosvg (requires `DYLD_FALLBACK_LIBRARY_PATH=$(brew --prefix cairo)/lib`).

## Alternatives rejected
Warm editorial identity (C) — wrong category signals; cloud-clip-art and generic-arrow marks — failed 16px legibility and distinctiveness tests.
