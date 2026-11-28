# EXP-C: Zero-Config Deploys — Design Doc

Status: approved (Phase-2 gate for EXP-C)
Depends on: EXP-0 (source pipeline — the promoted build dir is the detection root)
Phase: 2, order 1 of 3 (C → D → F)

## Scope

Deploy succeeds when the promoted build dir has **no Dockerfile**: the
daemon detects the runtime and generates a Dockerfile into the build
context before `docker build`. An existing `Dockerfile` always wins —
explicit config is the escape hatch and is never overwritten.

Detectable runtimes (from the plan): **Go, Node, Python/FastAPI**.
Anything else → typed `RUNTIME_UNSUPPORTED` error listing what was found
and what markers it looked for — never a silent guess.

## Design

### Detection (`pkg/detect`)

`pkg/detect` — new leaf package, table-driven, no daemon imports:

```go
type Runtime int // RuntimeGo | RuntimeNode | RuntimePython
type Result struct {
    Runtime Runtime
    Marker  string // the file that decided it, for the audit/log line
}
func Detect(dir string) (Result, error) // ErrRuntimeUnsupported
func Dockerfile(r Result, appPort int) string // generated Dockerfile text
```

Rule table, evaluated in order; first hit wins:

| Order | Marker file(s) | Runtime |
|---|---|---|
| 1 | `Dockerfile` | none — escape hatch, detection skipped |
| 2 | `go.mod`, else `*.go` at root | Go |
| 3 | `package.json` | Node |
| 4 | `requirements.txt` or `pyproject.toml` | Python |
| 5 | `app.py` or `main.py` at root | Python (weak — last) |

Ambiguity: markers are ordered by ecosystem specificity; a repo with
`go.mod` + `package.json` (asset tooling) is Go. The audit/log line
records `marker=` so misdetection is debuggable. Config override:
`[app] runtime` in `smallcloud.toml` (the field already exists,
default `"dockerfile"`). Enum semantics:

- `runtime = "auto"` (**new default**) — Dockerfile wins if present;
  else marker detection. Existing configs that set no runtime get this
  behavior for free; behavior only changes for Dockerfile-less trees
  (which failed before).
- `runtime = "go"|"node"|"python"` — forced runtime; wins over marker
  detection (still loses to an explicit Dockerfile).
- `runtime = "dockerfile"` — Dockerfile required; Dockerfile-less tree
  fails with `DOCKERFILE_MISSING` (preserves today's explicit opt-out).

### Generated Dockerfiles

Derived from `templates/*-sqlite/Dockerfile` — same base images, same
hardening (non-root user, `/data` chown, healthcheck on `/healthz`),
with `appPort` injected as `ENV PORT=<port>` and `EXPOSE`. Runtime
commands bind `0.0.0.0:$PORT` — **no fixed port** (fixes the template
port-drift risk; spec.Port is authoritative).

- **Go**: multi-stage `golang:1.26-alpine` build → `alpine:3.20` scratch-ish
  run stage, `CGO_ENABLED=0`, non-root user.
- **Node**: `node:22-alpine`, `npm ci` when `package-lock.json` exists
  else `npm install`, `USER node`, `node <main>` (main from
  `package.json` `main`/`scripts.start` → default `server.mjs`/`index.js`).
- **Python**: `python:3.12-slim`, `pip install -r requirements.txt`
  (FastAPI default deps when only a `.py` marker matched), uvicorn on
  `app:app`/`main:app` — resolved in that order.

### Deploy integration

Inside `DeployWithSource`, after `AppDir` resolution and before
`runtime.Start`: if `AppDir/Dockerfile` absent → `detect.Detect(AppDir)`
→ write `detect.Dockerfile(result, spec.Port)` to `AppDir/Dockerfile`.
The promoted build dir is daemon-owned, so writing there is safe; a
subsequent deploy of the same `source_ref` sees the generated file —
hash the source only (generated file added post-promotion, doesn't
perturb `source_ref`).

### Security notes

- Generated Dockerfiles are trusted-code-free: they only reference the
  detected runtime's own entrypoint + the user's source. `docker build`
  runs whatever the Dockerfile says — that's the existing build trust
  boundary (THREAT_MODEL), unchanged.
- `runtime` config override accepts only the three enum values — not a
  raw command — so config can't inject shell.
- Python weak-marker (`app.py` with no requirements) gets FastAPI
  defaults; if the file isn't FastAPI, build/healthcheck fails loudly —
  documented, not silently handled.

### Failure modes

| Case | Behavior |
|---|---|
| No marker matches | `RUNTIME_UNSUPPORTED` 422 + marker list |
| Detected but build fails | existing `docker build` error path |
| `runtime =` unknown value | `VALIDATION` 400 at config load |
| `runtime=dockerfile`, no Dockerfile | `DOCKERFILE_MISSING` 422 |
| Dockerfile + runtime config | Dockerfile wins; config ignored + log |

## Tests (test-plan: EXP-C detect rules, table-driven)

- `pkg/detect`: each marker→runtime row; priority ordering (go.mod+pkg.json
  → go); Dockerfile→skip; no-marker→error; generated Dockerfile parses +
  contains `PORT`; `runtime=` override wins; unknown runtime value errors.
- `daemon`: deploy a Dockerfile-less Go fixture → route live (stub
  runtime asserts spec.AppDir contains generated Dockerfile).

## Explicitly not in scope

- Multi-process/monorepo builds (detect at root only).
- Lockfile pinning of generated base-image digests (tags as in templates).
- Auto-detecting DB deps into the image — app's own requirements own that.
