package detect

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Dockerfile renders the generated build for a detected runtime. The
// app's configured listen port is injected as PORT and EXPOSEd — the
// runtime spec's port mapping is authoritative, not the template.
func Dockerfile(dir string, r Result, appPort int) (string, error) {
	switch r.Runtime {
	case RuntimeGo:
		return goDockerfile(appPort), nil
	case RuntimeNode:
		return nodeDockerfile(dir, appPort)
	case RuntimePython:
		return pythonDockerfile(dir, appPort)
	}
	return "", fmt.Errorf("no Dockerfile template for runtime %q", r.Runtime)
}

func goDockerfile(appPort int) string {
	return fmt.Sprintf(`FROM golang:1.26-alpine AS builder
WORKDIR /src
COPY . .
RUN if [ ! -f go.mod ]; then go mod init app; fi \
    && CGO_ENABLED=0 GOOS=linux go build -o /out/server .

FROM alpine:3.20
WORKDIR /app
ENV PORT=%d \
    SMALLCLOUD_DATA_DIR=/data
RUN addgroup -S smallcloud && adduser -S -G smallcloud smallcloud \
    && mkdir -p /data \
    && chown -R smallcloud:smallcloud /data
COPY --from=builder /out/server /app/server
USER smallcloud
EXPOSE %d
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
    CMD wget -q --spider "http://127.0.0.1:${PORT}/healthz" || exit 1
CMD ["/app/server"]
`, appPort, appPort)
}

type packageJSON struct {
	Main    string            `json:"main"`
	Scripts map[string]string `json:"scripts"`
}

// sanitizeNodeEntry bounds a package.json-derived entry before it lands
// in the generated CMD argv: no flag injection ("-e ..."), no path
// escape ("../", absolute), JS extensions or extensionless only.
func sanitizeNodeEntry(entry string) string {
	e := strings.TrimSpace(entry)
	if e == "" || strings.HasPrefix(e, "-") || strings.ContainsAny(e, "\x00\r\n") {
		return ""
	}
	clean := filepath.ToSlash(filepath.Clean(e))
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return ""
	}
	switch strings.ToLower(filepath.Ext(clean)) {
	case ".js", ".mjs", ".cjs", "":
		return clean
	}
	return ""
}

// nodeEntrypoint resolves main → npm start target → conventional files.
func nodeEntrypoint(dir string) string {
	var entry string
	if raw, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil {
		var pkg packageJSON
		if json.Unmarshal(raw, &pkg) == nil {
			entry = sanitizeNodeEntry(pkg.Main)
			if entry == "" {
				if start := strings.TrimSpace(pkg.Scripts["start"]); strings.HasPrefix(start, "node ") {
					entry = sanitizeNodeEntry(strings.TrimSpace(strings.TrimPrefix(start, "node ")))
				}
			}
		}
	}
	if entry != "" {
		return entry
	}
	for _, candidate := range []string{"server.mjs", "server.js", "index.mjs", "index.js", "main.js", "app.js"} {
		if _, err := os.Stat(filepath.Join(dir, candidate)); err == nil {
			return candidate
		}
	}
	return "index.js"
}

func nodeDockerfile(dir string, appPort int) (string, error) {
	install := `RUN npm install --omit=dev`
	if _, err := os.Stat(filepath.Join(dir, "package-lock.json")); err == nil {
		install = `RUN npm ci --omit=dev`
	}
	return fmt.Sprintf(`FROM node:22-alpine
WORKDIR /app
ENV PORT=%d \
    SMALLCLOUD_DATA_DIR=/data
COPY package*.json ./
%s
COPY --chown=node:node . .
RUN mkdir -p /data && chown -R node:node /data
USER node
EXPOSE %d
HEALTHCHECK --interval=15s --timeout=3s --start-period=5s --retries=3 \
    CMD ["node", "-e", "fetch('http://127.0.0.1:'+process.env.PORT+'/healthz').then(r=>{if(!r.ok)process.exit(1)}).catch(()=>process.exit(1))"]
CMD ["node", %q]
`, appPort, install, appPort, nodeEntrypoint(dir)), nil
}

// pythonEntrypoint prefers app.py then main.py → "app"/"main" module.
func pythonEntrypoint(dir string) string {
	for _, candidate := range []string{"app.py", "main.py"} {
		if _, err := os.Stat(filepath.Join(dir, candidate)); err == nil {
			return strings.TrimSuffix(candidate, ".py")
		}
	}
	return "app"
}

func pythonDockerfile(dir string, appPort int) (string, error) {
	install := `RUN pip install --no-cache-dir fastapi uvicorn`
	if _, err := os.Stat(filepath.Join(dir, "requirements.txt")); err == nil {
		install = `RUN pip install --no-cache-dir -r requirements.txt`
	} else if _, err := os.Stat(filepath.Join(dir, "pyproject.toml")); err == nil {
		install = `RUN pip install --no-cache-dir .`
	}
	return fmt.Sprintf(`FROM python:3.12-slim
WORKDIR /app
ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PORT=%d \
    SMALLCLOUD_DATA_DIR=/data
COPY . .
%s
RUN groupadd --system smallcloud \
    && useradd --system --gid smallcloud --no-create-home smallcloud \
    && mkdir -p /data \
    && chown -R smallcloud:smallcloud /data /app
USER smallcloud
EXPOSE %d
HEALTHCHECK --interval=15s --timeout=3s --start-period=5s --retries=3 \
    CMD ["python", "-c", "import os,urllib.request;urllib.request.urlopen('http://127.0.0.1:'+os.environ['PORT']+'/healthz')"]
CMD ["sh", "-c", "uvicorn %s:app --host 0.0.0.0 --port $PORT"]
`, appPort, install, appPort, pythonEntrypoint(dir)), nil
}
