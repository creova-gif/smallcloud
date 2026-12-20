package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// PR comments on the preview lifecycle (EXP-F P3,
// docs/designs/expfg-github-app.md). Preview deploys already report
// commit statuses; comments add the human surface — the preview URL
// and failure reasons land in the PR thread itself. Comments upsert
// on an HTML marker so repeated `synchronize` pushes update one
// comment instead of spamming the thread.
//
// Same credential + SSRF discipline as the status poster: host is a
// constant, repo/number validated, token resolved per-repo through the
// TokenSource chain (App → CP-vended → PAT).

// previewCommentMarker identifies the smallcloud-managed PR comment.
// Upsert matches on this substring; never write it in user-facing copy
// expectations — it's an implementation detail.
const previewCommentMarker = "<!-- smallcloud-preview -->"

// PRCommenter upserts a marked comment on a PR/issue thread.
type PRCommenter interface {
	UpsertComment(ctx context.Context, repo string, number int, body string) error
}

// githubPRCommenter posts to the GitHub issue-comments API (PRs are
// issues for commenting purposes). apiBase is injectable for tests.
type githubPRCommenter struct {
	client  *http.Client
	apiBase string
	tokens  TokenSource
}

func (c *githubPRCommenter) api() string {
	if c.apiBase != "" {
		return strings.TrimRight(c.apiBase, "/")
	}
	return "https://api.github.com"
}

func (c *githubPRCommenter) tokenFor(ctx context.Context, repo string) string {
	if c.tokens != nil {
		return c.tokens.TokenFor(ctx, repo)
	}
	return ""
}

func (c *githubPRCommenter) do(ctx context.Context, method, path string, payload any, repo string) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.api()+path, body)
	if err != nil {
		return 0, nil, err
	}
	tok := c.tokenFor(ctx, repo)
	if tok == "" {
		return 0, nil, fmt.Errorf("no forge credential for %s", repo)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := c.client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, raw, nil
}

// UpsertComment finds the existing smallcloud comment (marker match)
// and PATCHes it, else POSTs a new one. Comment spam on `synchronize`
// pushes is the failure mode this prevents.
func (c *githubPRCommenter) UpsertComment(ctx context.Context, repo string, number int, body string) error {
	repo, err := normalizeRepo(repo)
	if err != nil {
		return err
	}
	if number <= 0 {
		return fmt.Errorf("invalid PR number %d", number)
	}
	full := previewCommentMarker + "\n" + body

	// Look for our existing comment. GitHub caps at 100/page; preview
	// threads are short-lived so page 1 covers the managed comment in
	// practice — a missed match degrades to a duplicate, never a wrong
	// edit (we only PATCH bodies carrying our marker).
	status, raw, err := c.do(ctx, http.MethodGet,
		"/repos/"+repo+"/issues/"+strconv.Itoa(number)+"/comments?per_page=100", nil, repo)
	if err != nil {
		return err
	}
	if status == http.StatusOK {
		var comments []struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
		}
		if json.Unmarshal(raw, &comments) == nil {
			for _, cm := range comments {
				if strings.Contains(cm.Body, previewCommentMarker) {
					st, _, err := c.do(ctx, http.MethodPatch,
						"/repos/"+repo+"/issues/comments/"+strconv.FormatInt(cm.ID, 10),
						map[string]string{"body": full}, repo)
					if err != nil {
						return err
					}
					if st != http.StatusOK {
						return fmt.Errorf("patch comment: status %d", st)
					}
					return nil
				}
			}
		}
	} else if status != http.StatusNotFound {
		return fmt.Errorf("list comments: status %d", status)
	}
	st, _, err := c.do(ctx, http.MethodPost,
		"/repos/"+repo+"/issues/"+strconv.Itoa(number)+"/comments",
		map[string]string{"body": full}, repo)
	if err != nil {
		return err
	}
	if st != http.StatusCreated {
		return fmt.Errorf("post comment: status %d", st)
	}
	return nil
}

// --- daemon wiring ------------------------------------------------------

// SetPRCommenter overrides the PR comment transport (tests).
func (d *Daemon) SetPRCommenter(c PRCommenter) { d.commenter = c }

// prCommenter enables commenting when any forge credential path exists:
// PAT, local App minter, or a CP link that can vend installation tokens.
func (d *Daemon) prCommenter() PRCommenter {
	if d.commenter != nil {
		return d.commenter
	}
	ts := d.tokenSource()
	if ts.TokenFor(context.Background(), "") != "" || d.appMinter() != nil || d.CloudLinkState() != nil {
		return &githubPRCommenter{tokens: ts}
	}
	return nil
}

// postPREventComment upserts the managed PR comment — best-effort:
// failures audit, never propagate into the webhook response path.
func (d *Daemon) postPREventComment(orgID, appName, repo string, number int, body string) {
	c := d.prCommenter()
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := c.UpsertComment(ctx, repo, number, body); err != nil {
		d.audit.Record(AuditEvent{
			Type:  "gitops_comment_failed",
			OrgID: orgID, AppName: appName,
			Detail: fmt.Sprintf("repo=%s pr%d: %v", repo, number, err),
		})
	}
}

// previewCommentBody renders the managed comment for a preview state.
func previewCommentBody(state, sha, targetURL, detail string) string {
	short := sha
	if len(short) > 7 {
		short = short[:7]
	}
	var b strings.Builder
	b.WriteString("**smallcloud preview** — `" + short + "`\n\n")
	switch state {
	case "ready":
		b.WriteString("Preview is live: " + targetURL + "\n\n")
		b.WriteString("This comment updates on each push; it flips to _torn down_ when the PR closes.")
	case "failed":
		b.WriteString("Preview deploy **failed** at " + detail + " — details are in the `smallcloud/preview` commit status.\n\n")
		b.WriteString("Push a fix and this comment updates.")
	case "closed":
		b.WriteString("Preview environment torn down (PR closed).")
	default:
		b.WriteString("State: " + state)
	}
	return b.String()
}
