package daemon

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/creova-gif/smallcloud/pkg/config"
)

// RepoBinding is the operator-registered repo→app mapping (EXP-F). Only a
// bound repo may trigger deploys/previews — repository.full_name never
// maps to a tenant by itself (the spoof fix).
type RepoBinding struct {
	Repo    string `json:"repo"` // "owner/name", stored lowercase
	OrgID   string `json:"org_id"`
	AppName string `json:"app_name"`
	Branch  string `json:"branch"` // "" = repo default branch
}

var repoNameRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

var (
	ErrInvalidRepo    = errors.New("repo must be owner/name")
	ErrBindingExists  = errors.New("repo already bound")
	ErrBindingMissing = errors.New("repo not bound")
)

func normalizeRepo(repo string) (string, error) {
	repo = strings.ToLower(strings.TrimSpace(repo))
	if !repoNameRE.MatchString(repo) {
		return "", fmt.Errorf("%w: %q", ErrInvalidRepo, repo)
	}
	return repo, nil
}

// SourceFetcher pulls a source tarball for a repo+ref — injectable so
// tests never touch GitHub. The default is codeload over HTTPS.
type SourceFetcher interface {
	FetchTarball(ctx context.Context, repo, ref string) (io.ReadCloser, error)
}

// codeloadFetcher constructs the fetch URL — never takes it from the
// payload (SSRF allowlist: host is a constant, scheme pinned https,
// repo/ref validated).
type codeloadFetcher struct {
	client *http.Client
	token  string      // static fallback (tests, Gitea PATs)
	tokens TokenSource // App-aware resolver; wins when set
}

func (f *codeloadFetcher) tokenFor(ctx context.Context, repo string) string {
	if f.tokens != nil {
		return f.tokens.TokenFor(ctx, repo)
	}
	return f.token
}

var gitRefRE = regexp.MustCompile(`^[a-fA-F0-9]{7,64}$|^[a-zA-Z0-9][a-zA-Z0-9/_-]{0,254}$`)

func (f *codeloadFetcher) FetchTarball(ctx context.Context, repo, ref string) (io.ReadCloser, error) {
	repo, err := normalizeRepo(repo)
	if err != nil {
		return nil, err
	}
	if !gitRefRE.MatchString(ref) {
		return nil, fmt.Errorf("invalid git ref %q", ref)
	}
	url := "https://codeload.github.com/" + repo + "/tar.gz/" + ref
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if tok := f.tokenFor(ctx, repo); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	client := f.client
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("fetch %s: status %d", url, resp.StatusCode)
	}
	return resp.Body, nil
}

// SetSourceFetcher overrides the webhook source transport (tests).
func (d *Daemon) SetSourceFetcher(f SourceFetcher) { d.fetcher = f }

func (d *Daemon) sourceFetcher() SourceFetcher {
	if d.fetcher != nil {
		return d.fetcher
	}
	return &codeloadFetcher{tokens: d.tokenSource()}
}

// --- forge status reporting ------------------------------------------

// CommitStatus is a forge commit-status payload (GitHub statuses API
// shape — Gitea/Forgejo accept the same body).
type CommitStatus struct {
	State       string `json:"state"` // pending|success|failure|error
	Context     string `json:"context"`
	Description string `json:"description"`
	TargetURL   string `json:"target_url,omitempty"`
}

// StatusPoster reports a commit status back to the forge — injectable so
// tests never touch GitHub. A nil poster means the feature is off (no
// SMALLCLOUD_GIT_TOKEN configured).
type StatusPoster interface {
	PostStatus(ctx context.Context, repo, sha string, s CommitStatus) error
}

// githubStatusPoster posts to the GitHub commit-status API. Same SSRF
// discipline as codeloadFetcher: host is a constant, repo/sha validated,
// nothing in the URL comes from the webhook payload.
type githubStatusPoster struct {
	client *http.Client
	token  string      // static fallback (tests)
	tokens TokenSource // App-aware resolver; wins when set
}

func (p *githubStatusPoster) tokenFor(ctx context.Context, repo string) string {
	if p.tokens != nil {
		return p.tokens.TokenFor(ctx, repo)
	}
	return p.token
}

var gitSHA40RE = regexp.MustCompile(`^[a-fA-F0-9]{40}$`)

func (p *githubStatusPoster) PostStatus(ctx context.Context, repo, sha string, s CommitStatus) error {
	repo, err := normalizeRepo(repo)
	if err != nil {
		return err
	}
	if !gitSHA40RE.MatchString(sha) {
		return fmt.Errorf("invalid commit sha %q", sha)
	}
	switch s.State {
	case "pending", "success", "failure", "error":
	default:
		return fmt.Errorf("invalid status state %q", s.State)
	}
	body, err := json.Marshal(s)
	if err != nil {
		return err
	}
	url := "https://api.github.com/repos/" + repo + "/statuses/" + sha
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.tokenFor(ctx, repo))
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	client := p.client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("post status %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("post status %s: status %d", url, resp.StatusCode)
	}
	return nil
}

// SetStatusPoster overrides the forge status transport (tests).
func (d *Daemon) SetStatusPoster(p StatusPoster) { d.poster = p }

func (d *Daemon) statusPoster() StatusPoster {
	if d.poster != nil {
		return d.poster
	}
	ts := d.tokenSource()
	if ts.TokenFor(context.Background(), "") != "" || d.appMinter() != nil {
		return &githubStatusPoster{tokens: ts}
	}
	return nil
}

// postCommitStatus reports a deploy/preview outcome to the forge when a
// git token is configured. Best-effort: failures audit, never propagate.
func (d *Daemon) postCommitStatus(orgID, appName, repo, sha, state, statusCtx, desc, targetURL string) {
	p := d.statusPoster()
	if p == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := p.PostStatus(ctx, repo, sha, CommitStatus{
		State: state, Context: statusCtx, Description: desc, TargetURL: targetURL,
	})
	if err != nil {
		short := sha
		if len(short) > 7 {
			short = short[:7]
		}
		d.audit.Record(AuditEvent{
			Type:  "gitops_status_failed",
			OrgID: orgID, AppName: appName,
			Detail: fmt.Sprintf("repo=%s sha=%s ctx=%s: %v", repo, short, statusCtx, err),
		})
	}
}

// --- bindings CRUD ---------------------------------------------------

func (d *Daemon) AddBinding(repo, orgID, appName, branch string) (RepoBinding, error) {
	key, err := normalizeRepo(repo)
	if err != nil {
		return RepoBinding{}, err
	}
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return RepoBinding{}, err
	}
	b := RepoBinding{Repo: key, OrgID: orgID, AppName: appName, Branch: strings.TrimSpace(branch)}
	d.bindingsMu.Lock()
	if d.bindings == nil {
		d.bindings = make(map[string]RepoBinding)
	}
	if _, exists := d.bindings[key]; exists {
		d.bindingsMu.Unlock()
		return RepoBinding{}, fmt.Errorf("%w: %s", ErrBindingExists, key)
	}
	d.bindings[key] = b
	d.bindingsMu.Unlock()
	// persistNow must run after bindingsMu releases — SaveState reads
	// bindings under the same lock.
	d.persistNow()
	d.reportBinding(key, "add") // no-op when unlinked
	return b, nil
}

func (d *Daemon) RemoveBinding(repo string) error {
	key, err := normalizeRepo(repo)
	if err != nil {
		return err
	}
	d.bindingsMu.Lock()
	if _, ok := d.bindings[key]; !ok {
		d.bindingsMu.Unlock()
		return fmt.Errorf("%w: %s", ErrBindingMissing, key)
	}
	delete(d.bindings, key)
	d.bindingsMu.Unlock()
	d.persistNow()
	d.reportBinding(key, "remove") // no-op when unlinked
	return nil
}

// RemoveBindingForOrg deletes a binding only when it belongs to orgID —
// the org-scoped variant used by API callers so one tenant can't remove
// another's repo link on a shared daemon.
func (d *Daemon) RemoveBindingForOrg(repo, orgID string) error {
	key, err := normalizeRepo(repo)
	if err != nil {
		return err
	}
	d.bindingsMu.Lock()
	b, ok := d.bindings[key]
	if !ok || b.OrgID != orgID {
		d.bindingsMu.Unlock()
		return fmt.Errorf("%w: %s", ErrBindingMissing, key)
	}
	delete(d.bindings, key)
	d.bindingsMu.Unlock()
	d.persistNow()
	d.reportBinding(key, "remove") // no-op when unlinked
	return nil
}

func (d *Daemon) ListBindings() []RepoBinding {
	d.bindingsMu.RLock()
	defer d.bindingsMu.RUnlock()
	out := make([]RepoBinding, 0, len(d.bindings))
	for _, b := range d.bindings {
		out = append(out, b)
	}
	return out
}

func (d *Daemon) bindingFor(repo string) (RepoBinding, bool) {
	d.bindingsMu.RLock()
	defer d.bindingsMu.RUnlock()
	b, ok := d.bindings[strings.ToLower(strings.TrimSpace(repo))]
	return b, ok
}

// --- delivery dedupe --------------------------------------------------

const deliveryDedupeCap = 1024

func (d *Daemon) seenDelivery(id string) bool {
	if id == "" {
		return false
	}
	d.deliveriesMu.Lock()
	defer d.deliveriesMu.Unlock()
	if d.deliveries == nil {
		d.deliveries = make(map[string]time.Time)
	}
	if _, dup := d.deliveries[id]; dup {
		return true
	}
	// Bounded: at cap, drop the oldest quarter.
	if len(d.deliveries) >= deliveryDedupeCap {
		cutoff := time.Now().UTC().Add(-time.Hour)
		for k, ts := range d.deliveries {
			if ts.Before(cutoff) {
				delete(d.deliveries, k)
			}
		}
		if len(d.deliveries) >= deliveryDedupeCap {
			d.deliveries = make(map[string]time.Time)
		}
	}
	d.deliveries[id] = time.Now().UTC()
	return false
}

// forgetDelivery removes a dedupe mark so GitHub's redelivery of a
// FAILED deploy is retried instead of answered "duplicate_delivery".
func (d *Daemon) forgetDelivery(id string) {
	if id == "" {
		return
	}
	d.deliveriesMu.Lock()
	defer d.deliveriesMu.Unlock()
	delete(d.deliveries, id)
}

// --- event parsing ----------------------------------------------------

type githubPREvent struct {
	Action  string `json:"action"`
	Number  int    `json:"number"`
	HeadSHA string `json:"head_sha"`
	Repo    string `json:"repo"`
	// Fork marks PRs whose head lives in a different repository — their
	// code is untrusted and must never auto-deploy with parent secrets.
	Fork bool `json:"fork"`
}

type githubPRPayload struct {
	Action      string `json:"action"`
	Number      int    `json:"number"`
	PullRequest struct {
		Head struct {
			SHA  string `json:"sha"`
			Repo struct {
				FullName string `json:"full_name"`
				Fork     bool   `json:"fork"`
			} `json:"repo"`
		} `json:"head"`
	} `json:"pull_request"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

func parseGitHubPREvent(body []byte) (githubPREvent, error) {
	var p githubPRPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return githubPREvent{}, err
	}
	return githubPREvent{
		Action:  p.Action,
		Number:  p.Number,
		HeadSHA: p.PullRequest.Head.SHA,
		Repo:    p.Repository.FullName,
		Fork: p.PullRequest.Head.Repo.Fork ||
			(p.PullRequest.Head.Repo.FullName != "" && p.PullRequest.Head.Repo.FullName != p.Repository.FullName),
	}, nil
}

// defaultBranch extracts repository.default_branch from a push payload.
func repoDefaultBranch(body []byte) string {
	var p struct {
		Repository struct {
			DefaultBranch string `json:"default_branch"`
		} `json:"repository"`
	}
	if json.Unmarshal(body, &p) == nil {
		return p.Repository.DefaultBranch
	}
	return ""
}

// --- webhook dispatch --------------------------------------------------

// webhookOutcome is what the handler reports back to GitHub.
type webhookOutcome struct {
	Deploy bool   `json:"deploy"`
	Reason string `json:"reason,omitempty"`
}

// cfgFromAppMeta rebuilds a deploy config from persisted app metadata —
// the same inheritance shape DeployPreview uses, minus the Preview mark.
func cfgFromAppMeta(orgID, appName, domain string, m AppMeta) *config.Config {
	cfg := &config.Config{}
	cfg.App.OrgID = orgID
	cfg.App.Name = appName
	cfg.App.Domain = domain
	cfg.App.Port = 8000
	cfg.App.Healthcheck = m.Healthcheck
	cfg.App.Runtime = "auto"
	cfg.Resources.CPUMillicores = m.CPUMillicores
	cfg.Resources.MemoryMB = m.MemoryMB
	cfg.Storage.SQLitePath = m.SQLitePath
	cfg.Storage.ReplicaURL = m.ReplicaURL
	cfg.Storage.SyncMs = m.SyncMs
	cfg.Storage.ReadReplicas = m.ReadReplicas
	cfg.Storage.ReadReplicaMaxLagS = m.ReadReplicaMaxLagS
	if cfg.Storage.SyncMs <= 0 {
		cfg.Storage.SyncMs = 1000
	}
	cfg.Env = m.Env
	cfg.Budget.AlertAtPct = 80.0
	cfg.Budget.HardStop = true
	return cfg
}

// handlePush processes a bound push: dedupe → branch check → app check →
// async fetch+deploy. It returns the outcome for the 202 ack.
func (d *Daemon) handlePush(ev GitPushEvent, deliveryID, defaultBranch string) webhookOutcome {
	binding, bound := d.bindingFor(ev.Repository)
	if !bound {
		d.audit.Record(AuditEvent{Type: "gitops_unbound", Detail: "repo=" + ev.Repository})
		return webhookOutcome{Deploy: false, Reason: "unbound_repo"}
	}
	wantBranch := binding.Branch
	if wantBranch == "" {
		wantBranch = defaultBranch
	}
	if wantBranch != "" && ev.Branch != wantBranch {
		return webhookOutcome{Deploy: false, Reason: "branch_not_bound"}
	}
	if d.seenDelivery(deliveryID) {
		return webhookOutcome{Deploy: false, Reason: "duplicate_delivery"}
	}
	key := tenantKey(binding.OrgID, binding.AppName)
	d.metaMu.RLock()
	meta, hasMeta := d.appMeta[key]
	d.metaMu.RUnlock()
	if !hasMeta {
		d.audit.Record(AuditEvent{
			Type: "gitops_app_missing", OrgID: binding.OrgID, AppName: binding.AppName,
			Detail: "bound repo " + binding.Repo + " has no deployed app",
		})
		return webhookOutcome{Deploy: false, Reason: "app_not_deployed"}
	}
	// Bound concurrent webhook builds — each accepted delivery otherwise
	// spawns an unbounded fetch+build goroutine.
	select {
	case d.gitopsSem <- struct{}{}:
		go func() {
			defer func() { <-d.gitopsSem }()
			d.deployFromPush(ev, binding, meta, deliveryID)
		}()
	default:
		// Slot busy: un-mark the delivery so GitHub's redelivery can
		// retry once a build slot frees.
		d.forgetDelivery(deliveryID)
		return webhookOutcome{Deploy: false, Reason: "deploy_in_progress"}
	}
	return webhookOutcome{Deploy: true}
}

func (d *Daemon) deployFromPush(ev GitPushEvent, b RepoBinding, meta AppMeta, deliveryID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	releaseID := "push-" + ev.CommitSHA[:7]
	fail := func(stage string, err error) {
		d.audit.Record(AuditEvent{
			Type: "gitops_deploy_failed", OrgID: b.OrgID, AppName: b.AppName,
			Detail: fmt.Sprintf("%s: %v", stage, err),
		})
		d.postCommitStatus(b.OrgID, b.AppName, b.Repo, ev.CommitSHA, "failure", "smallcloud/deploy", stage+" failed", "")
		// Un-mark the delivery: a failed deploy must be retryable via
		// GitHub redelivery, not swallowed as a duplicate.
		d.forgetDelivery(deliveryID)
	}

	rc, err := d.sourceFetcher().FetchTarball(ctx, b.Repo, ev.CommitSHA)
	if err != nil {
		fail("fetch", err)
		return
	}
	defer rc.Close()
	sources := d.Sources()
	if sources == nil {
		fail("stage", errors.New("no state dir bound"))
		return
	}
	ref, _, err := sources.StageGitHubUpload(b.OrgID, b.AppName, "", gunzipReader(rc))
	if err != nil {
		fail("stage", err)
		return
	}
	cfg := cfgFromAppMeta(b.OrgID, b.AppName, meta.Domain, meta)
	if st, _ := d.budget.State(b.OrgID, b.AppName); st.MaxMonthlyUSD > 0 {
		cfg.Budget.MaxMonthlyUSD = st.MaxMonthlyUSD
	} else {
		cfg.Budget.MaxMonthlyUSD = 5.0
	}
	if _, err := d.DeployWithSource(cfg, releaseID, ref); err != nil {
		fail("deploy", err)
		return
	}
	d.audit.Record(AuditEvent{
		Type: "gitops_deploy", OrgID: b.OrgID, AppName: b.AppName,
		ReleaseID: releaseID,
		Detail:    fmt.Sprintf("repo=%s sha=%s ref=%s", b.Repo, ev.CommitSHA[:7], ref),
	})
	d.noteCommitSHA(b.OrgID, b.AppName, ev.CommitSHA)
	d.postCommitStatus(b.OrgID, b.AppName, b.Repo, ev.CommitSHA, "success", "smallcloud/deploy", "deployed "+releaseID, "")
}

// handlePREvent dispatches pull_request actions to the preview lifecycle.
func (d *Daemon) handlePREvent(ev githubPREvent, deliveryID string) webhookOutcome {
	binding, bound := d.bindingFor(ev.Repo)
	if !bound {
		d.audit.Record(AuditEvent{Type: "gitops_unbound", Detail: "repo=" + ev.Repo})
		return webhookOutcome{Deploy: false, Reason: "unbound_repo"}
	}
	if d.seenDelivery(deliveryID) {
		return webhookOutcome{Deploy: false, Reason: "duplicate_delivery"}
	}
	previewID := fmt.Sprintf("pr%d", ev.Number)

	switch ev.Action {
	case "opened", "reopened", "synchronize":
		// Fork PRs run untrusted code — auto-deploying them would hand
		// production env secrets to arbitrary repositories. Same-repo PR
		// authors already hold write access, so only forks are gated.
		if ev.Fork {
			d.audit.Record(AuditEvent{Type: "gitops_preview_fork_skipped",
				Detail: fmt.Sprintf("repo=%s pr%d", ev.Repo, ev.Number)})
			d.postPREventComment(binding.OrgID, binding.AppName, ev.Repo, ev.Number,
				"smallcloud does not auto-preview **fork pull requests** — the code is untrusted and would run with this app's secrets.\n\nPush the branch into this repository (or ask a maintainer) to get a preview.")
			return webhookOutcome{Deploy: false, Reason: "fork_pr"}
		}
		if ev.HeadSHA == "" {
			return webhookOutcome{Deploy: false, Reason: "missing_head_sha"}
		}
		// Same bound as push deploys — webhook spam must not spawn
		// unbounded fetch+build goroutines.
		select {
		case d.gitopsSem <- struct{}{}:
			go func() {
				defer func() { <-d.gitopsSem }()
				d.previewFromPR(ev, binding, previewID, deliveryID)
			}()
		default:
			d.forgetDelivery(deliveryID)
			return webhookOutcome{Deploy: false, Reason: "deploy_in_progress"}
		}
		return webhookOutcome{Deploy: true}
	case "closed":
		if err := d.DeletePreview(binding.OrgID, binding.AppName, previewID); err != nil && !errors.Is(err, ErrNoPreview) {
			d.audit.Record(AuditEvent{
				Type: "gitops_preview_failed", OrgID: binding.OrgID, AppName: binding.AppName,
				Detail: fmt.Sprintf("close pr%d: %v", ev.Number, err),
			})
		}
		d.postPREventComment(binding.OrgID, binding.AppName, ev.Repo, ev.Number,
			previewCommentBody("closed", ev.HeadSHA, "", ""))
		return webhookOutcome{Deploy: true}
	default:
		return webhookOutcome{Deploy: false, Reason: "action_ignored"}
	}
}

func (d *Daemon) previewFromPR(ev githubPREvent, b RepoBinding, previewID, deliveryID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	fail := func(stage string, err error) {
		d.audit.Record(AuditEvent{
			Type: "gitops_preview_failed", OrgID: b.OrgID, AppName: b.AppName,
			Detail: fmt.Sprintf("%s pr%d: %v", stage, ev.Number, err),
		})
		d.postCommitStatus(b.OrgID, b.AppName, b.Repo, ev.HeadSHA, "failure", "smallcloud/preview", stage+" failed", "")
		d.postPREventComment(b.OrgID, b.AppName, b.Repo, ev.Number,
			previewCommentBody("failed", ev.HeadSHA, "", stage))
		// Un-mark the delivery so GitHub's redelivery can retry —
		// a failed preview must not be swallowed as a duplicate.
		d.forgetDelivery(deliveryID)
	}
	rc, err := d.sourceFetcher().FetchTarball(ctx, b.Repo, ev.HeadSHA)
	if err != nil {
		fail("fetch", err)
		return
	}
	defer rc.Close()
	sources := d.Sources()
	if sources == nil {
		fail("stage", errors.New("no state dir bound"))
		return
	}
	ref, _, err := sources.StageGitHubUpload(b.OrgID, b.AppName, "", gunzipReader(rc))
	if err != nil {
		fail("stage", err)
		return
	}
	res, err := d.DeployPreview(PreviewRequest{
		OrgID:     b.OrgID,
		AppName:   b.AppName,
		PreviewID: previewID,
		SourceRef: ref,
	}, time.Now().UTC())
	if err != nil {
		fail("deploy", err)
		return
	}
	d.audit.Record(AuditEvent{
		Type: "gitops_preview", OrgID: b.OrgID, AppName: b.AppName,
		Detail: fmt.Sprintf("pr%d → %s", ev.Number, previewID),
	})
	d.postCommitStatus(b.OrgID, b.AppName, b.Repo, ev.HeadSHA, "success", "smallcloud/preview",
		fmt.Sprintf("preview pr%d ready", ev.Number), res.URL)
	d.postPREventComment(b.OrgID, b.AppName, b.Repo, ev.Number,
		previewCommentBody("ready", ev.HeadSHA, res.URL, ""))
}

// gunzipReader transparently decompresses a gzip stream; a plain tar
// passes through when the magic bytes aren't gzip.
func gunzipReader(r io.Reader) io.Reader {
	br, ok := r.(*bufio.Reader)
	if !ok {
		br = bufio.NewReader(r)
	}
	head, err := br.Peek(2)
	if err != nil && len(head) < 2 {
		return br
	}
	if head[0] == 0x1f && head[1] == 0x8b {
		if gz, err := gzip.NewReader(br); err == nil {
			return gz
		}
	}
	return br
}
