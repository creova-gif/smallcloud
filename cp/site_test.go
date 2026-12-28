package cp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/creova-gif/smallcloud/pkg/core"
)

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSiteServed(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	h := NewServer(store).Handler()

	for _, p := range []string{"/", "/index.html", "/features", "/docs.html", "/pricing", "/security", "/budget"} {
		rec := get(t, h, p)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", p, rec.Code)
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
			t.Fatalf("%s: content-type %q", p, rec.Header().Get("Content-Type"))
		}
	}
}

func TestSiteInjectsVersion(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	h := NewServer(store).Handler()

	rec := get(t, h, "/docs")
	if rec.Code != http.StatusOK {
		t.Fatalf("docs: %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "{{version}}") {
		t.Fatal("version placeholder not rendered")
	}
	if !strings.Contains(body, core.Version) {
		t.Fatalf("docs badge missing release version %s", core.Version)
	}
}

func TestSiteLinksConsole(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	h := NewServer(store).Handler()

	rec := get(t, h, "/")
	if !strings.Contains(rec.Body.String(), `href="/console"`) {
		t.Fatal("index nav missing console link")
	}
}

func TestSiteOriginSubstitution(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	h := NewServer(store).Handler()

	req := httptest.NewRequest(http.MethodGet, "/features", nil)
	req.Host = "cp.example.com"
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	body := rec.Body.String()
	if strings.Contains(body, "{{origin}}") {
		t.Fatal("origin placeholder not rendered")
	}
	for _, want := range []string{
		`href="https://cp.example.com/features"`,
		`content="https://cp.example.com/features"`,
		`content="https://cp.example.com/assets/og-image-1200x630.png"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q", want)
		}
	}
}

func TestSiteSitemapAndRobots(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	h := NewServer(store).Handler()

	rec := get(t, h, "/sitemap.xml")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "xml") {
		t.Fatalf("sitemap: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	body := rec.Body.String()
	if strings.Contains(body, "{{origin}}") {
		t.Fatal("sitemap origin placeholder not rendered")
	}
	for _, p := range sitePaths {
		if !strings.Contains(body, ">http://example.com"+p+"<") {
			t.Fatalf("sitemap missing %s", p)
		}
	}

	rec = get(t, h, "/robots.txt")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("robots: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !strings.Contains(rec.Body.String(), "Disallow: /console") ||
		!strings.Contains(rec.Body.String(), "Sitemap: http://example.com/sitemap.xml") {
		t.Fatalf("robots.txt body:\n%s", rec.Body.String())
	}
}

func TestSiteAssetsAndUnknown(t *testing.T) {
	store := NewStore(t.TempDir() + "/state.json")
	h := NewServer(store).Handler()

	rec := get(t, h, "/assets/site.css")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "css") {
		t.Fatalf("site.css: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec := get(t, h, "/nope"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown path: %d", rec.Code)
	}
	if rec := get(t, h, "/favicon.ico"); rec.Code != http.StatusOK {
		t.Fatalf("favicon: %d", rec.Code)
	}
}
