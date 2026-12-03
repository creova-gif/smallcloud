# SmallCloud — Developer Experience

**Classification:** Approved design
**Paper reference:** `16 / CLI & DevEx` (p-H-0)

## CLI: `sc` — single binary
```
sc init        detect runtime, name app
sc deploy      build → health → canary
sc releases    traffic split per release
sc promote     move candidate → stable
sc rollback    instant restore of stable
sc budget      spend vs cap, per app
sc logs -f     stream app + router logs
sc ssh         shell into a container
sc env set     secrets, masked, audited
```

## DX principles
- Same words as the UI: release, canary, cap, halt — one vocabulary across CLI/console/docs.
- Every destructive command prints what it will do before doing it.
- `--json` on every read command for scripting.
- No flags that silently fork behavior.
- Errors name the fix: "cap reached — run `sc budget raise storefront 12` or wait for reset".

## Docs contract
Getting started = install → init → deploy → see it in console. Every CLI doc page links the console equivalent and vice versa.
