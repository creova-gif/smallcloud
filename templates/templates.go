// Package templates embeds the curated starter applications shipped with
// the CLI so `smallcloud init --template <name>` works on any machine
// without a source checkout.
package templates

import (
	"embed"
	"fmt"
	"io/fs"
)

//go:embed fastapi-sqlite go-sqlite node-sqlite
var fsys embed.FS

// Info describes one gallery entry.
type Info struct {
	Name        string   `json:"name"`        // directory name inside the embed FS
	Aliases     []string `json:"aliases"`     // accepted --template values
	Description string   `json:"description"` //
	Port        int      `json:"port"`
}

// Catalog is the template gallery in display order.
var Catalog = []Info{
	{
		Name:        "fastapi-sqlite",
		Aliases:     []string{"fastapi", "python", "py"},
		Description: "FastAPI + SQLite (WAL) micro-SaaS starter with Litestream replication and health endpoint",
		Port:        8000,
	},
	{
		Name:        "go-sqlite",
		Aliases:     []string{"go", "golang"},
		Description: "Zero-dependency Go starter with SQLite storage and /healthz",
		Port:        8080,
	},
	{
		Name:        "node-sqlite",
		Aliases:     []string{"node", "nodejs", "js"},
		Description: "Node.js 22 ESM + SQLite starter with tests",
		Port:        8080,
	},
}

// Lookup resolves a --template value (directory name or alias) to a catalog
// entry.
func Lookup(name string) (Info, bool) {
	for _, info := range Catalog {
		if info.Name == name {
			return info, true
		}
		for _, a := range info.Aliases {
			if a == name {
				return info, true
			}
		}
	}
	return Info{}, false
}

// FS returns a filesystem rooted at the named template's directory.
func FS(name string) (fs.FS, error) {
	if _, ok := Lookup(name); !ok {
		return nil, fmt.Errorf("unknown template %q", name)
	}
	return fs.Sub(fsys, name)
}
