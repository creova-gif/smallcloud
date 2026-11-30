package daemon

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestOpenAPICoversRoutes asserts every registered mux route has a
// documented operation in docs/openapi.yaml — the spec drifted silently
// once (missing /mcp, /v1/cloud/link, bindings, previews, tokens, drill,
// source upload); this keeps it honest.
func TestOpenAPICoversRoutes(t *testing.T) {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatalf("read server.go: %v", err)
	}
	spec, err := os.ReadFile("../docs/openapi.yaml")
	if err != nil {
		t.Fatalf("read openapi.yaml: %v", err)
	}

	// mux registrations: HandleFunc("METHOD /path", ...) — plus the /mcp
	// mount, which is registered in a loop over method names.
	routeRE := regexp.MustCompile(`HandleFunc\("([A-Z]+) ([^"]+)"`)
	type route struct{ method, path string }
	var routes []route
	for _, m := range routeRE.FindAllStringSubmatch(string(src), -1) {
		routes = append(routes, route{method: m[1], path: m[2]})
	}
	for _, m := range []string{"GET", "POST", "DELETE"} {
		routes = append(routes, route{method: m, path: "/mcp"})
	}
	if len(routes) < 40 {
		t.Fatalf("only %d routes scanned — regex or file moved?", len(routes))
	}

	// Documented operations: "  /path:" under paths:, then "    method:" keys.
	pathRE := regexp.MustCompile(`(?m)^  (/\S*):$`)
	methodRE := regexp.MustCompile(`(?m)^    (get|post|put|delete|patch|head|options):$`)
	lines := strings.Split(string(spec), "\n")
	doc := map[string]map[string]bool{}
	var cur string
	for _, ln := range lines {
		if m := pathRE.FindStringSubmatch(ln); m != nil {
			cur = m[1]
			doc[cur] = map[string]bool{}
			continue
		}
		if cur != "" {
			if m := methodRE.FindStringSubmatch(ln); m != nil {
				doc[cur][m[1]] = true
			}
		}
	}

	for _, r := range routes {
		ops, ok := doc[r.path]
		if !ok {
			t.Errorf("%s %s: path missing from openapi.yaml", r.method, r.path)
			continue
		}
		if !ops[strings.ToLower(r.method)] {
			t.Errorf("%s %s: method not documented (have %v)", r.method, r.path, ops)
		}
	}
}
