package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type staticTokens struct{ tok string }

func (s staticTokens) TokenFor(context.Context, string) string { return s.tok }

// fakeGitHubAPI serves the issue-comments endpoints and records calls.
type fakeGitHubAPI struct {
	srv       *httptest.Server
	posts     atomic.Int32
	patches   atomic.Int32
	listCalls atomic.Int32
	existing  []map[string]any // returned by GET comments
	postBody  string
}

func newFakeGitHubAPI(t *testing.T, existing []map[string]any) *fakeGitHubAPI {
	t.Helper()
	f := &fakeGitHubAPI{existing: existing}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/comments"):
			f.listCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(f.existing)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
			f.posts.Add(1)
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			f.postBody = body["body"]
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "/issues/comments/"):
			f.patches.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func TestUpsertCommentPostsWhenNoneExists(t *testing.T) {
	api := newFakeGitHubAPI(t, nil)
	c := &githubPRCommenter{apiBase: api.srv.URL, tokens: staticTokens{"tok-123"}}
	err := c.UpsertComment(context.Background(), "owner/repo", 7, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if api.posts.Load() != 1 || api.patches.Load() != 0 {
		t.Fatalf("posts=%d patches=%d", api.posts.Load(), api.patches.Load())
	}
	if !strings.Contains(api.postBody, previewCommentMarker) || !strings.Contains(api.postBody, "hello") {
		t.Fatalf("body missing marker/content: %q", api.postBody)
	}
}

func TestUpsertCommentPatchesExistingMarker(t *testing.T) {
	api := newFakeGitHubAPI(t, []map[string]any{
		{"id": float64(99), "body": "unrelated"},
		{"id": float64(42), "body": previewCommentMarker + "\nold body"},
	})
	c := &githubPRCommenter{apiBase: api.srv.URL, tokens: staticTokens{"tok-123"}}
	if err := c.UpsertComment(context.Background(), "owner/repo", 7, "new body"); err != nil {
		t.Fatal(err)
	}
	if api.patches.Load() != 1 || api.posts.Load() != 0 {
		t.Fatalf("posts=%d patches=%d", api.posts.Load(), api.patches.Load())
	}
}

func TestUpsertCommentValidation(t *testing.T) {
	c := &githubPRCommenter{apiBase: "http://127.0.0.1:1", tokens: staticTokens{"tok"}}
	if err := c.UpsertComment(context.Background(), "bad repo!", 1, "x"); err == nil {
		t.Fatal("expected repo validation error")
	}
	if err := c.UpsertComment(context.Background(), "owner/repo", 0, "x"); err == nil {
		t.Fatal("expected PR number error")
	}
}

func TestUpsertCommentNoToken(t *testing.T) {
	api := newFakeGitHubAPI(t, nil)
	c := &githubPRCommenter{apiBase: api.srv.URL, tokens: staticTokens{""}}
	if err := c.UpsertComment(context.Background(), "owner/repo", 1, "x"); err == nil {
		t.Fatal("expected no-credential error")
	}
}

func TestPreviewCommentBodyStates(t *testing.T) {
	ready := previewCommentBody("ready", "abcdef123456", "https://p.example", "")
	if !strings.Contains(ready, "https://p.example") || !strings.Contains(ready, "`abcdef1`") {
		t.Fatalf("ready body: %q", ready)
	}
	failed := previewCommentBody("failed", "abcdef123456", "", "fetch")
	if !strings.Contains(failed, "failed") || !strings.Contains(failed, "fetch") {
		t.Fatalf("failed body: %q", failed)
	}
	closed := previewCommentBody("closed", "abcdef123456", "", "")
	if !strings.Contains(closed, "torn down") {
		t.Fatalf("closed body: %q", closed)
	}
}

func TestPostPREventCommentBestEffort(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	var calls atomic.Int32
	d.SetPRCommenter(commenterFunc(func(ctx context.Context, repo string, number int, body string) error {
		calls.Add(1)
		return nil
	}))
	d.postPREventComment("org1", "app1", "owner/repo", 3, "body")
	if calls.Load() != 1 {
		t.Fatalf("calls=%d", calls.Load())
	}
}

type commenterFunc func(context.Context, string, int, string) error

func (f commenterFunc) UpsertComment(ctx context.Context, repo string, number int, body string) error {
	return f(ctx, repo, number, body)
}
