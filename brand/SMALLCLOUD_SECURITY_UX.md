# SmallCloud — Security UX

**Classification:** Concept exploration → security page designed (`15g / Security & Trust`, `226-0`)

## Principles rendered in UI

- **Masked by default:** secrets render `••••` everywhere; reveal is explicit, labeled "reveal" (not icon-only), and audit-logged.
- **Tokens are power:** API token shown once at creation, then only its name/scope/expiry.
- **Destructive = confirmed:** delete app, restore volume, resume-from-halt, delete account all type-to-confirm (object name or amount). All are audit-logged with actor + timestamp.
- **Scopes visible:** tokens/keys list scope (`org`, `app`, `read-only`) in plain words — "this token can deploy apps and read logs", not raw scope strings alone.
- **No credential custody:** node registration is CLI-only (`sc node register`) because the daemon handshake happens on the machine; the console never collects node SSH credentials.

## Webhook signatures

Outbound alert webhooks are HMAC-SHA256 signed. The UI shows signing status and where the secret lives — never the secret.

## Honest framing — the three-column rule (`15g`)

The public security page and in-product security surfaces use one structure:

| Column | Meaning | Examples |
|---|---|---|
| ● In place today | Verified claims | Caddy auto-TLS · cgroups v2 isolation · env secrets on your node, not our control plane · HMAC webhooks · export-before-delete |
| ▲ In progress — not promised | Real work, real dates, no guarantees | SOC 2 Type I (in audit) · console MFA · SAML/SSO · external uptime probe · secrets at-rest encryption |
| ◌ Your responsibility | Boundary stated plainly | OS patching on your node · SSH key hygiene · app-level vulnerabilities · off-site backup of your SQLite store |

The product states what it does *not* protect: "SmallCloud secures its control plane; your app's own auth is yours." Nothing in the ▲ column may be marketed as existing.

## Disclosure UX

security@ contact shown with PGP key + response SLA; policy versioned ("policy v1.2 · reviewed Mar") — trust artifacts carry dates, not vibes.
