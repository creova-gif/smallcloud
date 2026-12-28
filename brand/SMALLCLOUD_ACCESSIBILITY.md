# SmallCloud — Accessibility

**Classification:** Approved design
**Paper reference:** `18 / Accessibility` (p-J-0)

## Target
WCAG 2.2 AA. Ops consoles must be operable under pressure — a 3am deploy failure must be diagnosable with keyboard + screen reader.

## Contrast (verified pairs)
text-on-dark/forest 12.6:1 AAA · ink/white 14.1:1 AAA · ink-secondary/white 5.9:1 AA · sage-ink/cloud 5.1:1 AA · sage-ink/white 5.7:1 AA · amber-deep/warning tint 6.8:1 AA · mint-deep/healthy tint 4.6:1 AA.
Mint (#B7F3AC) is decorative/large-type on dark only — never body text.
`sage` (#81978C) is ~2.9:1 on light surfaces — decorative and on-dark text only; all small text on light surfaces uses `sage-ink` (semantic `text-muted-strong`).

## Status beyond color
`●` healthy/stable · `◐` deploying/canary/in-flight · `▲` warning/degraded · `✕` failed · `■` halted · `○` offline. Glyph + word + tint, always.

## Interaction requirements
- Focus: 2px evergreen ring, never removed.
- Targets ≥24px (36px destructive).
- ⌘K is a fast path — every action also exists in menus.
- Tables: real headers, keyboard-sortable, status column reads icon+word.
- Dialogs: focus-trap, Esc closes non-destructive, destructive = type-to-confirm.
- Log stream = polite live region; alerts = assertive.
- Motion ≤200ms ease-out, respects prefers-reduced-motion → stepped states.
