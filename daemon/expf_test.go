package daemon

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeFetcher struct {
	calls int
	err   error
}

func (f *fakeFetcher) FetchTarball(_ context.Context, repo, ref string) (io.ReadCloser, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := []byte("FROM scratch\n")
	_ = tw.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0o644, Size: int64(len(body))})
	_, _ = tw.Write(body)
	_ = tw.Close()
	return io.NopCloser(&buf), nil
}

func waitAudit(t *testing.T, d *Daemon, eventType string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, e := range d.audit.Snapshot() {
			if e.Type == eventType {
				return true
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// drainGitops blocks until every in-flight webhook build goroutine has
// released its slot, then frees the drain. waitAudit/waitPosts observe an
// event inside the goroutine — they are not a completion barrier — so a
// test can return while a worker still writes under t.TempDir, which
// flakes as "TempDir RemoveAll cleanup: directory not empty" (seen in CI).
func drainGitops(d *Daemon) {
	for i := 0; i < cap(d.gitopsSem); i++ {
		d.gitopsSem <- struct{}{}
	}
	for i := 0; i < cap(d.gitopsSem); i++ {
		<-d.gitopsSem
	}
}

type postedStatus struct {
	repo, sha string
	s         CommitStatus
}

type fakePoster struct {
	mu    sync.Mutex
	posts []postedStatus
	err   error
}

func (p *fakePoster) PostStatus(_ context.Context, repo, sha string, s CommitStatus) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.posts = append(p.posts, postedStatus{repo: repo, sha: sha, s: s})
	return p.err
}

func waitPosts(t *testing.T, p *fakePoster, n int, timeout time.Duration) []postedStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		got := len(p.posts)
		p.mu.Unlock()
		if got >= n {
			p.mu.Lock()
			out := append([]postedStatus(nil), p.posts...)
			p.mu.Unlock()
			return out
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

func boundDaemon(t *testing.T) (*Daemon, *fakeFetcher) {
	t.Helper()
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	d.SetRuntime(&stubContainerRuntime{upstream: "127.0.0.1:18001"})
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("parent deploy: %v", err)
	}
	if _, err := d.AddBinding("acme/micro-crm", "org-alpha", "micro-crm", ""); err != nil {
		t.Fatalf("bind: %v", err)
	}
	f := &fakeFetcher{}
	d.SetSourceFetcher(f)
	return d, f
}

func pushEv(repo, branch, sha string) GitPushEvent {
	return GitPushEvent{Repository: repo, Branch: branch, CommitSHA: sha, Pusher: "dev"}
}

func TestPushUnboundRepoRejected(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	out := d.handlePush(pushEv("acme/other", "main", "abc1234"), "d1", "main")
	if out.Deploy || out.Reason != "unbound_repo" {
		t.Fatalf("expected unbound_repo, got %+v", out)
	}
}

func TestPushWrongBranchRejected(t *testing.T) {
	d, _ := boundDaemon(t)
	out := d.handlePush(pushEv("acme/micro-crm", "dev", "abc1234"), "d2", "main")
	if out.Deploy || out.Reason != "branch_not_bound" {
		t.Fatalf("expected branch_not_bound, got %+v", out)
	}
}

func TestPushBoundRepoDeploys(t *testing.T) {
	d, f := boundDaemon(t)
	defer drainGitops(d)
	out := d.handlePush(pushEv("acme/micro-crm", "main", "0123456789abcdef"), "d3", "main")
	if !out.Deploy {
		t.Fatalf("expected deploy, got %+v", out)
	}
	if !waitAudit(t, d, "gitops_deploy", 3*time.Second) {
		t.Fatal("expected gitops_deploy audit")
	}
	if f.calls != 1 {
		t.Fatalf("expected 1 fetch, got %d", f.calls)
	}
}

func TestPushRedeployPreservesReadReplicas(t *testing.T) {
	d, _ := boundDaemon(t)
	// A gitops redeploy rebuilds config from AppMeta — storage replica
	// flags must survive or the app silently drops out of replica wants.
	key := tenantKey("org-alpha", "micro-crm")
	d.metaMu.Lock()
	m := d.appMeta[key]
	m.ReadReplicas = true
	m.ReadReplicaMaxLagS = 45
	d.appMeta[key] = m
	d.metaMu.Unlock()

	out := d.handlePush(pushEv("acme/micro-crm", "main", "0123456789abcdef"), "d-rr", "main")
	if !out.Deploy {
		t.Fatalf("expected deploy, got %+v", out)
	}
	if !waitAudit(t, d, "gitops_deploy", 3*time.Second) {
		t.Fatal("expected gitops_deploy audit")
	}
	d.metaMu.RLock()
	got := d.appMeta[key]
	d.metaMu.RUnlock()
	if !got.ReadReplicas || got.ReadReplicaMaxLagS != 45 {
		t.Fatalf("read replica config lost on gitops redeploy: %+v", got)
	}
}

func TestPushDuplicateDeliveryDeduped(t *testing.T) {
	d, _ := boundDaemon(t)
	defer drainGitops(d)
	d.handlePush(pushEv("acme/micro-crm", "main", "0123456789abcdef"), "dup-1", "main")
	// Wait for the async deploy so its source writes finish before TempDir cleanup.
	waitAudit(t, d, "gitops_deploy", 3*time.Second)
	out := d.handlePush(pushEv("acme/micro-crm", "main", "0123456789abcdef"), "dup-1", "main")
	if out.Deploy || out.Reason != "duplicate_delivery" {
		t.Fatalf("expected duplicate_delivery, got %+v", out)
	}
}

func TestPushBoundAppNeverDeployed(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.AddBinding("acme/ghost", "org-alpha", "ghost-app", ""); err != nil {
		t.Fatalf("bind: %v", err)
	}
	out := d.handlePush(pushEv("acme/ghost", "main", "abc1234"), "d4", "main")
	if out.Deploy || out.Reason != "app_not_deployed" {
		t.Fatalf("expected app_not_deployed, got %+v", out)
	}
}

func TestPullRequestOpensPreview(t *testing.T) {
	d, _ := boundDaemon(t)
	defer drainGitops(d)
	out := d.handlePREvent(githubPREvent{
		Action: "opened", Number: 42, HeadSHA: "0123456789abcdef", Repo: "acme/micro-crm",
	}, "pr-1")
	if !out.Deploy {
		t.Fatalf("expected deploy, got %+v", out)
	}
	if !waitAudit(t, d, "gitops_preview", 3*time.Second) {
		t.Fatal("expected gitops_preview audit")
	}
	if got := len(d.ListPreviews("org-alpha", "micro-crm")); got != 1 {
		t.Fatalf("expected 1 preview, got %d", got)
	}
}

func TestPullRequestClosedDeletesPreview(t *testing.T) {
	d, _ := boundDaemon(t)
	_, err := d.DeployPreview(PreviewRequest{
		OrgID: "org-alpha", AppName: "micro-crm", PreviewID: "pr42",
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	out := d.handlePREvent(githubPREvent{
		Action: "closed", Number: 42, Repo: "acme/micro-crm",
	}, "pr-2")
	if !out.Deploy {
		t.Fatalf("expected deploy=true, got %+v", out)
	}
	if got := len(d.ListPreviews("org-alpha", "micro-crm")); got != 0 {
		t.Fatalf("expected 0 previews after close, got %d", got)
	}
}

const testSHA = "0123456789abcdef0123456789abcdef01234567"

func TestCommitStatusPostedOnPreview(t *testing.T) {
	d, _ := boundDaemon(t)
	defer drainGitops(d)
	p := &fakePoster{}
	d.SetStatusPoster(p)
	out := d.handlePREvent(githubPREvent{
		Action: "opened", Number: 42, HeadSHA: testSHA, Repo: "acme/micro-crm",
	}, "pr-status-1")
	if !out.Deploy {
		t.Fatalf("expected deploy, got %+v", out)
	}
	posts := waitPosts(t, p, 1, 3*time.Second)
	if posts == nil {
		t.Fatal("expected a commit status post")
	}
	got := posts[0]
	if got.repo != "acme/micro-crm" || got.sha != testSHA {
		t.Fatalf("wrong target: %+v", got)
	}
	if got.s.State != "success" || got.s.Context != "smallcloud/preview" {
		t.Fatalf("wrong status: %+v", got.s)
	}
	if !strings.Contains(got.s.TargetURL, ".preview.") {
		t.Fatalf("expected preview target_url, got %q", got.s.TargetURL)
	}
}

func TestCommitStatusFailureOnFetchError(t *testing.T) {
	d, f := boundDaemon(t)
	defer drainGitops(d)
	f.err = errors.New("codeload down")
	p := &fakePoster{}
	d.SetStatusPoster(p)
	out := d.handlePREvent(githubPREvent{
		Action: "opened", Number: 7, HeadSHA: testSHA, Repo: "acme/micro-crm",
	}, "pr-status-2")
	if !out.Deploy {
		t.Fatalf("expected deploy, got %+v", out)
	}
	posts := waitPosts(t, p, 1, 3*time.Second)
	if posts == nil {
		t.Fatal("expected a failure status post")
	}
	if posts[0].s.State != "failure" || posts[0].s.Context != "smallcloud/preview" {
		t.Fatalf("wrong status: %+v", posts[0].s)
	}
}

func TestNoPosterWithoutToken(t *testing.T) {
	t.Setenv("SMALLCLOUD_GIT_TOKEN", "")
	d := NewDaemon(t.TempDir(), t.TempDir())
	if d.statusPoster() != nil {
		t.Fatal("expected nil poster without SMALLCLOUD_GIT_TOKEN")
	}
}

func TestStatusPostValidatesSHA(t *testing.T) {
	p := &githubStatusPoster{token: "x"}
	if err := p.PostStatus(context.Background(), "acme/web", "../../etc", CommitStatus{State: "success"}); err == nil {
		t.Fatal("expected sha validation error")
	}
	if err := p.PostStatus(context.Background(), "acme/web", testSHA, CommitStatus{State: "bogus"}); err == nil {
		t.Fatal("expected state validation error")
	}
}

func TestBindingsCRUD(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	b, err := d.AddBinding("Acme/Web", "org-alpha", "micro-crm", "main")
	if err != nil {
		t.Fatalf("AddBinding: %v", err)
	}
	if b.Repo != "acme/web" {
		t.Fatalf("repo not normalized: %q", b.Repo)
	}
	if _, err := d.AddBinding("acme/web", "org-alpha", "micro-crm", ""); !errors.Is(err, ErrBindingExists) {
		t.Fatalf("expected ErrBindingExists, got %v", err)
	}
	if _, err := d.AddBinding("not-a-repo", "org-alpha", "micro-crm", ""); !errors.Is(err, ErrInvalidRepo) {
		t.Fatalf("expected ErrInvalidRepo, got %v", err)
	}
	if got := len(d.ListBindings()); got != 1 {
		t.Fatalf("expected 1 binding, got %d", got)
	}
	if err := d.RemoveBinding("acme/web"); err != nil {
		t.Fatalf("RemoveBinding: %v", err)
	}
	if err := d.RemoveBinding("acme/web"); !errors.Is(err, ErrBindingMissing) {
		t.Fatalf("expected ErrBindingMissing, got %v", err)
	}
}

func TestFetchRejectsBadRef(t *testing.T) {
	f := &codeloadFetcher{}
	if _, err := f.FetchTarball(context.Background(), "acme/web", "../../../etc/passwd"); err == nil {
		t.Fatal("expected ref validation error")
	}
	if _, err := f.FetchTarball(context.Background(), "acme/web", "file:///etc"); err == nil {
		t.Fatal("expected ref validation error")
	}
}

func TestGunzipReaderPassesPlainTar(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "f", Mode: 0o644, Size: 1})
	_, _ = tw.Write([]byte("x"))
	_ = tw.Close()
	want := buf.Len()
	out, err := io.ReadAll(gunzipReader(&buf))
	if err != nil || len(out) != want {
		t.Fatalf("plain tar corrupted: %v (%d of %d bytes)", err, len(out), want)
	}
}

// Org-scoped binding management: list filters by org_id, delete requires
// the owning org so one tenant can't unlink another's repo on a shared
// daemon.
func TestBindingOrgScopeHTTP(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	if _, err := d.AddBinding("acme/web", "org-alpha", "micro-crm", "main"); err != nil {
		t.Fatalf("AddBinding alpha: %v", err)
	}
	if _, err := d.AddBinding("acme/api", "org-beta", "other-app", ""); err != nil {
		t.Fatalf("AddBinding beta: %v", err)
	}
	h := d.HandlerWithAuth("secret")
	do := func(method, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		req.Header.Set("Authorization", "Bearer secret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := do(http.MethodGet, "/v1/bindings?org_id=org-alpha")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	var list struct {
		Bindings []RepoBinding `json:"bindings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(list.Bindings) != 1 || list.Bindings[0].Repo != "acme/web" {
		t.Fatalf("org filter leaked bindings: %+v", list.Bindings)
	}

	// Wrong org cannot delete.
	rec = do(http.MethodDelete, "/v1/bindings?repo=acme/web&org_id=org-beta")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-org delete: expected 404, got %d", rec.Code)
	}
	if _, ok := d.bindingFor("acme/web"); !ok {
		t.Fatal("cross-org delete removed the binding")
	}

	// Owning org deletes.
	rec = do(http.MethodDelete, "/v1/bindings?repo=acme/web&org_id=org-alpha")
	if rec.Code != http.StatusOK {
		t.Fatalf("owner delete: %d %s", rec.Code, rec.Body)
	}
	if _, ok := d.bindingFor("acme/web"); ok {
		t.Fatal("binding still present after owner delete")
	}
}
