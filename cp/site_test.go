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
