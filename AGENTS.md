# Shared Engineering Standards (Antigravity, Claude, Devin, GStack)

1. **Architecture & Decisions:** Record every non-trivial design choice in `docs/adr/` using `docs/adr/000-template.md`.
2. **Code Quality & Static Analysis:**
   - **Python:** Python 3.12+, `mypy --strict`, `ruff check`, Pydantic v2. Never use bare `except Exception: pass`.
   - **Rust:** `rustfmt`, `cargo clippy -- -D warnings`, `cargo audit`. Never use `.unwrap()` or `.expect()` in production paths.
   - **Go:** `gofmt`, `go vet ./...`, `go test -race ./...`. Always check returned errors explicitly.
3. **Testing & Verification:** Every PR must include deterministic unit tests. Never claim benchmarks without running them.
4. **Security:** Never commit `.env` files, API keys, or PII/PHI fixtures.
5. **Moat-Driven Engineering:** smallcloud's competitive advantages are tracked in `docs/strategy/moat-register.yaml` (narrative: `docs/strategy/COMPETITIVE_MOATS.md`). Every significant PR must state which moat it strengthens (or why the change is necessary for usability/reliability/security). Never claim a moat maturity level (M0–M6) without an evidence reference in the register; never weaken an existing moat (e.g. honest degraded states, budget hard-stops, audit trail) without an explicit ADR. Update the register in the same PR when a change alters a moat's capabilities, maturity, or next milestone.
