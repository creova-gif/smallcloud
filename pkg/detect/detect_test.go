package detect

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDetectMarkers(t *testing.T) {
	cases := []struct {
		name    string
		files   map[string]string
		runtime Runtime
		marker  string
	}{
		{"go.mod", map[string]string{"go.mod": "module x"}, RuntimeGo, "go.mod"},
		{"go source only", map[string]string{"main.go": "package main"}, RuntimeGo, "main.go"},
		{"package.json", map[string]string{"package.json": `{}`}, RuntimeNode, "package.json"},
		{"requirements", map[string]string{"requirements.txt": "fastapi"}, RuntimePython, "requirements.txt"},
		{"pyproject", map[string]string{"pyproject.toml": "[project]"}, RuntimePython, "pyproject.toml"},
		{"bare app.py", map[string]string{"app.py": "print(1)"}, RuntimePython, "app.py"},
		{"bare main.py", map[string]string{"main.py": "print(1)"}, RuntimePython, "main.py"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, contents := range tc.files {
				writeFile(t, dir, name, contents)
			}
			res, err := Detect(dir)
			if err != nil {
				t.Fatalf("Detect: %v", err)
			}
			if res.Runtime != tc.runtime || res.Marker != tc.marker {
				t.Fatalf("got %+v, want runtime=%v marker=%q", res, tc.runtime, tc.marker)
			}
		})
	}
}

func TestDetectPriorityGoOverNode(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module x")
	writeFile(t, dir, "package.json", `{"name":"assets"}`)
	res, err := Detect(dir)
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	if res.Runtime != RuntimeGo {
		t.Fatalf("go.mod+package.json should detect go, got %v", res.Runtime)
	}
}

func TestDetectUnsupported(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "README.md", "hello")
	_, err := Detect(dir)
	if !errors.Is(err, ErrRuntimeUnsupported) {
		t.Fatalf("expected ErrRuntimeUnsupported, got %v", err)
	}
	if !strings.Contains(err.Error(), "looked for") {
		t.Fatalf("error should list markers: %v", err)
	}
}

func TestHasDockerfile(t *testing.T) {
	dir := t.TempDir()
	if HasDockerfile(dir) {
		t.Fatal("no Dockerfile should report false")
	}
	writeFile(t, dir, "Dockerfile", "FROM scratch")
	if !HasDockerfile(dir) {
		t.Fatal("Dockerfile present should report true")
	}
}

func TestParseRuntime(t *testing.T) {
	for name, want := range map[string]Runtime{"go": RuntimeGo, "node": RuntimeNode, "python": RuntimePython} {
		if got, err := ParseRuntime(name); err != nil || got != want {
			t.Fatalf("ParseRuntime(%q) = %v, %v", name, got, err)
		}
	}
	if _, err := ParseRuntime("ruby"); err == nil {
		t.Fatal("expected error for unknown runtime")
	}
	if _, err := ParseRuntime("auto"); err == nil {
		t.Fatal("auto is a deploy decision, not a runtime")
	}
}

func TestGeneratedDockerfileGo(t *testing.T) {
	dir := t.TempDir()
	df, err := Dockerfile(dir, Result{Runtime: RuntimeGo, Marker: "go.mod"}, 18042)
	if err != nil {
		t.Fatalf("Dockerfile: %v", err)
	}
	for _, want := range []string{"golang:1.26-alpine", "PORT=18042", "EXPOSE 18042", "go build"} {
		if !strings.Contains(df, want) {
			t.Fatalf("go Dockerfile missing %q:\n%s", want, df)
		}
	}
}

func TestGeneratedDockerfileNodeEntrypoint(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "package.json", `{"main":"src/start.js","scripts":{"start":"node src/start.js"}}`)
	writeFile(t, dir, "package-lock.json", `{}`)
	df, err := Dockerfile(dir, Result{Runtime: RuntimeNode, Marker: "package.json"}, 18043)
	if err != nil {
		t.Fatalf("Dockerfile: %v", err)
	}
	if !strings.Contains(df, `CMD ["node", "src/start.js"]`) {
		t.Fatalf("expected resolved entrypoint:\n%s", df)
	}
	if !strings.Contains(df, "npm ci") {
		t.Fatalf("lockfile should select npm ci:\n%s", df)
	}

	dir2 := t.TempDir()
	writeFile(t, dir2, "package.json", `{}`)
	writeFile(t, dir2, "server.mjs", "// x")
	df, _ = Dockerfile(dir2, Result{Runtime: RuntimeNode, Marker: "package.json"}, 18043)
	if !strings.Contains(df, `CMD ["node", "server.mjs"]`) || !strings.Contains(df, "npm install") {
		t.Fatalf("expected server.mjs + npm install:\n%s", df)
	}
}

func TestGeneratedDockerfilePythonEntrypoint(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "requirements.txt", "fastapi")
	writeFile(t, dir, "main.py", "x = 1")
	df, err := Dockerfile(dir, Result{Runtime: RuntimePython, Marker: "requirements.txt"}, 18044)
	if err != nil {
		t.Fatalf("Dockerfile: %v", err)
	}
	if !strings.Contains(df, "uvicorn main:app") || !strings.Contains(df, "-r requirements.txt") {
		t.Fatalf("expected main:app + requirements install:\n%s", df)
	}

	dir2 := t.TempDir()
	writeFile(t, dir2, "app.py", "x = 1")
	df, _ = Dockerfile(dir2, Result{Runtime: RuntimePython, Marker: "app.py"}, 18044)
	if !strings.Contains(df, "uvicorn app:app") || !strings.Contains(df, "fastapi uvicorn") {
		t.Fatalf("expected app:app + default deps:\n%s", df)
	}
}

func TestDockerfileUnknownRuntime(t *testing.T) {
	if _, err := Dockerfile(t.TempDir(), Result{Runtime: Runtime(99)}, 8000); err == nil {
		t.Fatal("expected error for unknown runtime")
	}
}

func TestSanitizeNodeEntry(t *testing.T) {
	cases := map[string]string{
		"index.js":           "index.js",
		"src/server.js":      "src/server.js",
		"server":             "server",
		"-e require('x')":    "",
		"--inspect index.js": "",
		"../escape.js":       "",
		"/abs/path.js":       "",
		"mod.ts":             "",
		"":                   "",
		"  spaced.js  ":      "spaced.js",
	}
	for in, want := range cases {
		if got := sanitizeNodeEntry(in); got != want {
			t.Errorf("sanitizeNodeEntry(%q) = %q, want %q", in, got, want)
		}
	}
}
