// Package detect identifies a buildable runtime in a source tree and
// renders the Dockerfile that builds it (EXP-C zero-config deploys).
// An explicit Dockerfile in the tree always wins over detection.
package detect

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrRuntimeUnsupported means no marker matched any known runtime.
var ErrRuntimeUnsupported = errors.New("no supported runtime detected")

type Runtime int

const (
	RuntimeGo Runtime = iota
	RuntimeNode
	RuntimePython
)

func (r Runtime) String() string {
	switch r {
	case RuntimeGo:
		return "go"
	case RuntimeNode:
		return "node"
	case RuntimePython:
		return "python"
	}
	return "unknown"
}

// ParseRuntime maps a config `runtime` value to a Runtime. Only the
// forced-runtime enum values parse — "auto" and "dockerfile" are
// deploy-path decisions, not runtimes.
func ParseRuntime(s string) (Runtime, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "go":
		return RuntimeGo, nil
	case "node":
		return RuntimeNode, nil
	case "python":
		return RuntimePython, nil
	}
	return 0, fmt.Errorf("unknown runtime %q (want auto|dockerfile|go|node|python)", s)
}

// Result records which runtime matched and the marker that decided it.
type Result struct {
	Runtime Runtime
	Marker  string
}

// HasDockerfile reports whether dir already ships an explicit build.
func HasDockerfile(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "Dockerfile"))
	return err == nil
}

// Detect applies the ordered marker table; first hit wins.
func Detect(dir string) (Result, error) {
	exists := func(names ...string) (string, bool) {
		for _, n := range names {
			if _, err := os.Stat(filepath.Join(dir, n)); err == nil {
				return n, true
			}
		}
		return "", false
	}
	glob := func(pattern string) (string, bool) {
		matches, _ := filepath.Glob(filepath.Join(dir, pattern))
		if len(matches) > 0 {
			return filepath.Base(matches[0]), true
		}
		return "", false
	}

	// Ordered by ecosystem specificity — go.mod beats a stray package.json
	// used only for asset tooling; a bare *.py file is the weakest signal.
	if m, ok := exists("go.mod"); ok {
		return Result{Runtime: RuntimeGo, Marker: m}, nil
	}
	if m, ok := glob("*.go"); ok {
		return Result{Runtime: RuntimeGo, Marker: m}, nil
	}
	if m, ok := exists("package.json"); ok {
		return Result{Runtime: RuntimeNode, Marker: m}, nil
	}
	if m, ok := exists("requirements.txt", "pyproject.toml"); ok {
		return Result{Runtime: RuntimePython, Marker: m}, nil
	}
	if m, ok := exists("app.py", "main.py"); ok {
		return Result{Runtime: RuntimePython, Marker: m}, nil
	}
	return Result{}, fmt.Errorf("%w: looked for go.mod/*.go, package.json, requirements.txt/pyproject.toml, app.py/main.py", ErrRuntimeUnsupported)
}
