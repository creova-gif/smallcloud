# ADR-015: CP-side org export via daemon push-upload

- **Status:** Accepted
- **Owner:** Devin (for Justin Mafie)

## Context

MOAT-SWITCH-03 shipped `smallcloud export` on the daemon (`GET /v1/export`
→ tar.gz of audit + snapshots + configs + bindings). The hosted path is
incomplete: a customer of the control plane cannot export an org whose
daemon is remote, because relayed tunnel responses are capped
(`maxTaskResponseBytes` = 8MiB daemon-side, `maxTunnelResponse` = 12MiB
CP-side, both buffered in memory). Real export bundles — per-app
`replica.db` snapshots — routinely exceed that.

Two ways to move a large daemon→CP payload exist:

1. **Chunked tunnel protocol** — split the response across multiple
   `TunnelResult` messages reassembled by task ID. Requires protocol
   versioning, reassembly state, partial-failure semantics, and
   back-compat with older daemons.
2. **Push-upload** — the daemon streams the bundle directly to a
   dedicated CP endpoint over ordinary HTTPS, authenticated by its
   existing tunnel credential plus a single-use capability token minted
   per export request.

## Decision

Push-upload (option 2).

Flow:

1. `GET /v1/export?org_id=` on the CP (account-authed) resolves the org,
   picks the online linked daemon, mints a single-use upload token
   bound to `(daemonID, orgID, expiry)`, and enqueues a tunnel task
   `GET /v1/export?org_id=<org.Name>` carrying header
   `X-Smallcloud-Export-Upload: <token>`.
2. The daemon's `handleExport` builds the bundle as today, then — when
   the header is present and the daemon is cloud-linked — streams the
   tarball to `POST {cloudLink.CPURL}/v1/tunnel/export-upload` with its
   tunnel credential (`Bearer <daemonID>:<secret>`) and the token. The
   task result is a small JSON receipt (`{"uploaded": true, ...}`), well
   under the tunnel cap.
3. The CP upload endpoint validates daemon auth + token (single-use,
   TTL ~10min), streams the body to a temp file (cap 4GiB), and records
   the path against the token.
4. When the task result arrives, the CP handler streams the stored file
   to the customer and deletes it. A sweeper removes abandoned uploads
   (customer disconnect, daemon crash mid-upload) after a TTL.

Orgs are single-serving-daemon today (`OnlineDaemonForOrg`), so "CP-side
aggregation" is a relay + off-tunnel transfer, not a merge. If multi-
primary-daemon orgs ever exist, each daemon's bundle can be fetched by
the same mechanism and surfaced as a manifest of per-daemon bundles.

## Alternatives Considered

- **Chunked tunnel results** — rejected: new framing, reassembly state,
  and failure semantics for a problem that only affects bulk *files*.
  The codebase already established the push pattern for large uploads
  (`/v1/apps/{org}/{app}/source/chunks/...`); this mirrors it for
  downloads.
- **Range-request slicing through the tunnel** — rejected: the daemon
  regenerates the bundle per request (tar.gz is not deterministic), so
  N chunks = N full bundle builds unless a short-lived export cache is
  added; more moving parts than push-upload for no benefit.
- **CP pulls via relay then stores** — same thing as today; the blocker
  is the response cap itself, not the pull direction.

## Consequences & Failure Modes

- Daemon must be cloud-linked and new enough to honor the upload
  header; older daemons overflow the bounded recorder and the CP
  returns 502 — surfaced honestly, not silently truncated.
- Upload endpoint is daemon-authed + single-use-token bound to
  org+daemon; a stolen tunnel secret can already read/write all of that
  daemon's org data, so the token adds no new trust — it only prevents
  cross-request replay and caps blast radius per export.
- Temp files hold customer data on the CP host for minutes; mitigated
  by 0700 temp dir, immediate delete after serve, and a TTL sweeper.
  Documented in THREAT_MODEL additions.
- Export bundles can be large; the 4GiB upload cap and per-request
  timeouts bound resource use. Larger exports remain a future
  chunked-upload extension if ever needed.
