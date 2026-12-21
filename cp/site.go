package cp

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"

	"github.com/creova-gif/smallcloud/pkg/core"
)

//go:embed site
var siteFS embed.FS

// sitePages maps clean (and legacy .html) request paths to embedded files.
var sitePages = map[string]string{
	"/":              "index.html",
	"/index":         "index.html",
	"/index.html":    "index.html",
	"/features":      "features.html",
	"/features.html": "features.html",
	"/budget":        "budget.html",
	"/budget.html":   "budget.html",
	"/docs":          "docs.html",
	"/docs.html":     "docs.html",
	"/pricing":       "pricing.html",
	"/pricing.html":  "pricing.html",
	"/security":      "security.html",
	"/security.html": "security.html",
	"/favicon.ico":   "assets/logo-mark.svg",
}

// siteAssets serves /assets/* out of the embedded tree.
var siteAssets = http.StripPrefix("/assets/",
	http.FileServerFS(subFS(siteFS, "site/assets")))

func subFS(f fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(f, dir)
	if err != nil {
		panic("cp: embedded site assets missing: " + err.Error())
	}
	return sub
}

// handleSite serves the marketing site (approved Paper artboards, p-G-0)
// from the CP itself — no separate static host. HTML is rendered at
// request time so the release version badge tracks the binary, and the
// nav CTA links straight into /console on the same origin.
func (s *Server) handleSite(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/assets/") {
		w.Header().Set("Cache-Control", "public, max-age=300")
		siteAssets.ServeHTTP(w, r)
		return
	}
	f, ok := sitePages[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	b, err := siteFS.ReadFile("site/" + f)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "site page missing")
		return
	}
	switch {
	case strings.HasSuffix(f, ".svg"):
		w.Header().Set("Content-Type", "image/svg+xml")
	default:
		b = []byte(strings.ReplaceAll(string(b), "{{version}}", core.Version))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}
