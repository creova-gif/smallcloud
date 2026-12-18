# SmallCloud: Zero-Ops Cloud for Small Software & Micro-SaaS — Competitive Benchmarking & Evaluation Methodology

**Repository:** `smallcloud`

## 1. Comparison Baselines
Every release is benchmarked where applicable against:
1. Manual customer workflows.
2. Generic foundation-model-only wrappers.
3. Relevant open-source alternatives and established commercial vendors.
4. Previous versions of `smallcloud` (regression gating).

## 2. Core Metrics
- **Accuracy & Invariant Compliance:** Deterministic correctness on domain edge cases.
- **Reliability & Failure Recovery:** Behavior under timeouts, malformed inputs, and offline/retry scenarios.
- **Latency, Throughput & Cost per Successful Outcome:** End-to-end execution efficiency.
- **Security & Privacy:** Zero secret/PII leakage and full STRIDE control enforcement.

## 3. Result Separation Rule
All benchmark outputs in `benchmarks/` and `evals/` MUST explicitly tag their environment tier: `synthetic`, `laboratory`, `pilot`, or `production`. Never present synthetic results as production proof.
