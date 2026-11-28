# SmallCloud — Security UX

**Classification:** Concept exploration

## Principles rendered in UI
- **Masked by default:** secrets render `••••` everywhere; reveal is explicit + audit-logged.
- **Tokens are power:** API token shown once at creation, then only its name/scope/expiry.
- **Destructive = confirmed:** delete/restore/halt-resume all type-to-confirm; all are audit-logged with actor + timestamp.
- **Scopes visible:** tokens/keys list their scope (`org`, `app`, `read-only`) in plain words.
- **Plain-language security:** "this token can deploy apps and read logs" — not raw scope strings alone.

## Honest framing
UI states what it does *not* protect: "SmallCloud secures its control plane; your app's own auth is yours."

## Webhook signatures
Outbound alert webhooks are HMAC-signed; the UI shows the signing status and where the secret lives — never the secret.
