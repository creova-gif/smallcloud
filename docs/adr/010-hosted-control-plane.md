# ADR-010: Hosted Control Plane — Tunnel Transport and Trust Model
- **Status:** Accepted
- **Owner:** Justin Mafie

Supersedes ADR-007 for the billing surface: a hosted tier now exists
(`smallcloud-cp`, `deploy --cloud`, Stripe subscriptions), and ADR-007's
own text deferred to this decision rather than being amended.

## Context

EXP-B's deferred half needed a control plane: accounts, orgs, Stripe
billing, `deploy --cloud`, webhook relay to daemons that may sit behind
NAT. Two questions mattered most: how traffic reaches a non-exposed
daemon, and how the CP calls the daemon without becoming a god-mode
backdoor past the tenant-isolation model (EXP-B scoped tokens).

## Decision

**Long-poll request relay, not a persistent channel.** The daemon dials
out: `GET /v1/tunnel/poll` blocks ~25s for work, tasks execute against
the daemon's own `Handler()`, results POST to `/v1/tunnel/respond`. CP
relay path: `/v1/relay/{daemonID}/<daemon path>`. Stdlib-only — no
WebSocket/h2 dependency for a <100-line task envelope.

**CP mints a scoped token; caller credentials never cross.** At link
time CP generates an org-scoped `sc_cp_*` TokenRecord (same shape as
EXP-B `sc_*` tokens) sent in the register response; the daemon installs
only its sha256 hash. Relayed requests are stamped with the relay token
— the daemon sees ordinary locally-scoped requests, so scope enforcement,
audit, and tenant filtering apply unchanged. The caller's `Authorization`
(tunnel cred or account token) is explicitly stripped before the task
reaches the daemon.

**HMAC verification stays end-to-end.** GitHub/Stripe webhook bodies +
signature headers forward verbatim; the daemon verifies its own secret.
CP routes by repo index (fed by daemon `binding` events); it is
transport, not a trust point.

**Metering flows up, enforcement stays local.** `RecordSpend` deltas
report over `/v1/tunnel/events`; the 402 breaker never leaves the daemon.

**Hosted compute is a flag, not a config shape.** `compute: hosted` orgs
route through the same tunnel to CP-launched worker daemons (same
binary, `role: "worker"`), but `SetHostedEnabled`/`SMALLCLOUD_HOSTED_COMPUTE`
must be flipped deliberately — the 501 response names THREAT_MODEL §4.2
compute isolation as the prerequisite. Selling hosted compute cannot
happen accidentally.

**CP state is a JSON snapshot, atomically persisted** (tmp+rename, 0600)
on every mutation; tunnel queues/waiters are in-memory only.

## Alternatives Considered

- **WebSocket/h2 persistent channel**: real-time push and streaming, but
  needs an external dep (stdlib has no WS) and connection-state machinery.
  Long-poll delivers the same semantics with an http.Client + bounded
  backoff; upgrade path is open if tasks ever need streaming.
- **CP as a pass-through with the caller's token**: simplest code, but
  forwards operator-grade credentials to every daemon and bypasses scope
  narrowing. Rejected — a leaked tunnel credential must never equal
  daemon admin.
- **Pull metering (CP polls daemons)**: would need inbound reachability
  and CP-side scheduling; push-over-tunnel matches the relay direction
  and works behind NAT.
- **Postgres for CP state**: correct at multi-instance scale; JSON is
  right at single-CP scale and the swap is contained to `cp/store.go`.

## Consequences & Failure Modes

- Relay latency floor is the poll cadence (sub-second when a poll is
  already in flight — near-constant at sustained load).
- A daemon restart never re-authenticates manually: `CloudLink` persists
  in `DaemonState`; tunnel resumes and re-reports bindings.
- CP restart loses in-flight tasks (caller sees timeout, retries) but no
  durable state — link codes stay consumed, creds re-authenticate.
- `RelaySecret` and managed bucket keys persist in CP state at 0600 —
  the file is the trust boundary; disk encryption is an ops concern.
- Hosted compute remains blocked until §4.2 isolation (rootless builds
  or microVMs) exists — that is infra work, not more code here.
