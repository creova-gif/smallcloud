# ADR-018: Boxlet `ContainerRuntime` backend for hosted compute

- **Status:** Accepted (design); implementation gated on Linux verification
- **Owner:** Justin Mafie

## Context

THREAT_MODEL §4.2 requires a hardened container substrate for hosted
multi-tenant compute. Docker remains the dev/self-host default behind
the 4-method `ContainerRuntime` interface (`daemon/runtime.go`:
Start/Stop/Running/Logs). Boxlet (`../boxlet`, Rust) is the selected
production substrate: seccomp→cBPF, cgroup v2 (CPU/mem/pids/io),
rootless userns, optional microVM backend, tamper-evident audit.

This ADR records the integration design after auditing the boxlet CLI
and library surface (`src/main.rs`, `src/linux/mod.rs`, `src/policy.rs`,
`src/serve.rs`). smallcloud's dev machine is macOS; boxlet is
Linux-only (userns/cgroup v2/namespaces), so implementation and
evidence must be produced on a Linux host.

## Verified boxlet surface (audited 2026-01)

- **Lifecycle maps cleanly.** `boxlet create -b <bundle> <id>` →
  `start` → `state` → `kill` → `delete --force` → `list --json`
  covers the `ContainerRuntime` contract. `config.json` is honored
  verbatim; `linux.resources` (cpu/memory/pids/io) is applied via
  cgroup v2 by `LinuxBackend`.
- **Ingress gap.** `host_port → guest_port` loopback publishing
  (`IngressRule`, `127.0.0.1:<host_port>` only, never `0.0.0.0`) exists
  **only inside `boxlet serve`** under `NetworkMode::Mediated`
  (`src/policy.rs:81`, `src/serve.rs:284` — rejected outside serve).
  Plain `create`/`start` containers get networking solely from the
  OCI spec's namespace list; there is no publish mechanism. smallcloud
  requires `127.0.0.1:PORT → container PORT`.
- **Logs gap.** `LinuxBackend::create` wires container stdio as
  `Stdio::inherit()` (`src/linux/mod.rs:131`). The `boxlet create`
  process exits after spawning init, but the init keeps the inherited
  FDs — so the adapter can spawn `boxlet create` detached with
  stdout/stderr redirected to per-container log files and `Logs()`
  tails them. No boxlet change needed.
- **Image gap.** `boxlet image import` consumes boxlet's own rootfs
  tar format, not `docker save` archives. The pipeline must be:
  `docker build` → export rootfs (`docker create`+`docker export`, or
  `buildah from`/`umoci`) → synthesize `config.json` from the image
  config (Entrypoint/Cmd/Env/WorkingDir/User/ExposedPorts) →
  `boxlet image pack|unpack` as needed.
- **Mounts.** OCI `spec.mounts` bind entries cover the SQLite host-dir
  mount; destination path and `ro` flag map directly. The 0777
  chmod convention for tenant sqlite dirs carries over unchanged.

## Decision

Implement `daemon/boxlet.go` — `BoxletRuntime` satisfying
`ContainerRuntime` — selected by `SMALLCLOUD_RUNTIME=boxlet`
(the selection seam already exists in `cli/cli.go:709`; today any
non-`docker` value falls back to noop with a warning). Linux-only:
the binary compiles everywhere but `Start` returns a clear
`RUNTIME_UNSUPPORTED` error off Linux, matching the existing
`RUNTIME_UNSUPPORTED` path in `daemon/server.go`.

Phased delivery, each phase independently mergeable:

1. **Bundle synthesis + lifecycle.** `docker build` → rootfs export →
   `config.json` generation → `boxlet create/start/state/kill/delete`.
   Network: `none` initially (apps that need egress get it via the
   documented EdgeGate path, ADR pending); **no ingress** — `Start`
   returns the upstream URL but the port is unreachable until phase 2.
   This phase is *not* user-visible-enabled: gate behind an explicit
   `SMALLCLOUD_RUNTIME=boxlet` opt-in and document the limitation.
2. **Ingress.** Preferred: upstream boxlet change exposing
   `IngressRule`-equivalent publishing on the container path (small,
   mirrors serve's forwarder). Fallback: spec-level host networking
   with the app binding `127.0.0.1` — rejected unless boxlet confirms
   the namespace semantics, since it changes the bind contract.
3. **Logs + polish.** Detached `boxlet create` with log-file
   redirection; `Logs()` tails with the same `tail N` semantics as
   `docker logs`.

## Alternatives Considered

- **Stay Docker-only.** Rejected: THREAT_MODEL §4.2 names Boxlet the
  hosted-compute substrate; Docker's daemon+socket model is the wrong
  trust boundary for multi-tenant hosted workloads.
- **Kubernetes/CRI-O shim.** Rejected: operational scope far exceeds
  the product's single-node, budget-capped deployment model (ADR-008).
- **`boxlet serve` as the runtime.** Rejected for app serving: `/runs`
  is a bounded-execution API (timeout, captured output), not a
  long-running container supervisor; ingress exists there but the
  lifecycle model does not match `ContainerRuntime`.
- **Build the adapter now, verify later on macOS.** Rejected:
  boxlet cannot run off Linux; shipping unverifiable runtime code
  violates the honest-maturity rule. Unit tests may cover CLI arg
  construction via a fake `boxlet` binary (same pattern as
  `DockerRuntime` tests), but the adapter is marked
  implemented-unverified until the Linux drill passes.

## Consequences & Failure Modes

- **Verification dependency:** phase 1+ require a Linux host with
  cgroup v2 + userns; the `verify-boxlet` skill flow (Linux Docker)
  is the evidence path. Until then G7 stays "Designed" in the
  completion tracker — not "Implemented".
- **Bundle synthesis is the riskiest piece:** image-config →
  `config.json` translation must preserve Env ordering, User, WorkingDir,
  and ExposedPorts→ingress mapping or apps will boot wrong. Mitigation:
  golden-fixture tests comparing synthesized spec against `docker
  inspect` output for the template gallery images.
- **Ingress is a cross-repo dependency:** if boxlet does not accept
  the container-path publishing change, phase 2 needs the serve-mode
  rework or a documented "boxlet apps unreachable" limitation that
  would block hosted use — escalate before building phase 1 UI.
- **No capability regression:** Docker stays the default;
  `SMALLCLOUD_RUNTIME=boxlet` is opt-in. Rollback is env-only.
