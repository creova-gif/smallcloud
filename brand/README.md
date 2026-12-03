# SmallCloud — Brand & Design Deliverables

End-to-end brand identity and product design system. Companion workspace:
**Paper:** https://app.paper.design/file/01M8HPGJS1WXFXV2BH9X1C4AHA (21 pages, 82 tokens, native editable artboards)

## Contents
- 29 strategy/system/UX docs (`SMALLCLOUD_*.md`) — see `SMALLCLOUD_DESIGN_QA.md` for the per-deliverable status table.
- `SMALLCLOUD_DESIGN_TOKENS.json` — 82 tokens, raw→semantic.
- `assets/svg/` — canonical vector assets (mark, lockups, app icon, avatar, GitHub banner, OG image).
- `assets/png/` — rasterized variants (512/256/64 marks, app icons, lockups, banner, OG).
- `assets/favicon/` — `favicon.svg` + 16/32px PNGs.

## Regenerating rasters
```bash
DYLD_FALLBACK_LIBRARY_PATH=$(brew --prefix cairo)/lib \
  python3 -c "import cairosvg; cairosvg.svg2png(url='assets/svg/logo-mark.svg', write_to='assets/png/logo-mark-512.png', output_width=512)"
```

## Identity decision record
See `docs/adr/003-brand-identity.md`.
