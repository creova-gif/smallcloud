package cp

import (
	"embed"
	"fmt"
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

// sitePaths lists the canonical marketing pages for sitemap.xml.
var sitePaths = []string{"/", "/features", "/budget", "/docs", "/pricing", "/security"}

// requestOrigin rebuilds the externally-visible origin for canonical,
// OpenGraph, and sitemap URLs. X-Forwarded-Proto wins when a TLS-terminating
// proxy fronts the CP; otherwise TLS state decides.
func requestOrigin(r *http.Request) string {
	proto := r.Header.Get("X-Forwarded-Proto")
	if proto == "" {
		if r.TLS != nil {
			proto = "https"
		} else {
			proto = "http"
		}
	}
	return proto + "://" + r.Host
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
	origin := requestOrigin(r)
	switch r.URL.Path {
	case "/robots.txt":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = fmt.Fprintf(w, "User-agent: *\nAllow: /\nDisallow: /console\nDisallow: /v1/\n\nSitemap: %s/sitemap.xml\n", origin)
		return
	case "/sitemap.xml":
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=300")
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
		sb.WriteString(`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
		for _, p := range sitePaths {
			fmt.Fprintf(&sb, "  <url><loc>%s%s</loc></url>\n", origin, p)
		}
		sb.WriteString("</urlset>\n")
		_, _ = w.Write([]byte(sb.String()))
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
		page := strings.ReplaceAll(string(b), "{{version}}", core.Version)
		page = strings.ReplaceAll(page, "{{origin}}", origin)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(page))
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}
