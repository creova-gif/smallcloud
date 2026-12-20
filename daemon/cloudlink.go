package daemon

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// CloudLink is the daemon's registration into the control plane — a
// pairing-code exchange produces the sc_cp_* credential, then the tunnel
// client long-polls for relayed work (hosted-control-plane.md §2).
type CloudLink struct {
	CPURL    string `json:"cp_url"`
	DaemonID string `json:"daemon_id"`
	Secret   string `json:"secret"` // daemon-side only; CP stores only the hash
	LinkedAt string `json:"linked_at"`
	// ManagedBucket is the org's CP-provisioned replica destination —
	// pulled at tunnel start, applied at deploy when config doesn't set
	// its own replica_url.
	ManagedBucket *ManagedBucketCreds `json:"managed_bucket,omitempty"`
	// RelayTokenID is the daemon-side ID of the CP-minted relay token —
	// revoked on unlink so the credential can't outlive the link.
	RelayTokenID string `json:"relay_token_id,omitempty"`
}

// ManagedBucketCreds is the daemon-side view of the org's managed
// Litestream bucket (cp.ManagedBucket).
type ManagedBucketCreds struct {
	Bucket    string `json:"bucket"`
	OrgName   string `json:"org_name"`
	Region    string `json:"region,omitempty"`
	Endpoint  string `json:"endpoint,omitempty"`
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
}

// cpTask mirrors cp.TunnelTask without importing the cp package (the
// daemon must not depend on the control plane).
type cpTask struct {
	ID      string            `json:"id"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
	Body    []byte            `json:"body"`
}

type cpResult struct {
	ID      string            `json:"id"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    []byte            `json:"body"`
	Error   string            `json:"error,omitempty"`
}

// CloudRegister exchanges a one-time pairing code for a link credential.
func (d *Daemon) CloudRegister(ctx context.Context, cpURL, code, label string) (*CloudLink, error) {
	cpURL = strings.TrimRight(strings.TrimSpace(cpURL), "/")
	if cpURL == "" || strings.TrimSpace(code) == "" {
		return nil, errors.New("cp_url and pairing code are required")
	}
	// The pairing exchange and every later tunnel call carry credentials
	// — plaintext http is only acceptable to a loopback CP.
	u, err := url.Parse(cpURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("cp_url must be an http(s) URL")
	}
	if u.Scheme == "http" {
		switch h := u.Hostname(); h {
		case "localhost", "127.0.0.1", "::1":
		default:
			return nil, errors.New("cp_url must use https outside loopback")
		}
	}
	body, _ := json.Marshal(map[string]string{"code": code, "label": label})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cpURL+"/v1/daemons/register", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("register with control plane: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("register failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out struct {
		Daemon struct {
			ID string `json:"id"`
		} `json:"daemon"`
		Secret string `json:"secret"`
		Relay  struct {
			Record TokenRecord `json:"record"`
			Secret string      `json:"secret"`
		} `json:"relay"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Secret == "" {
		return nil, fmt.Errorf("bad register response: %v", err)
	}
	link := &CloudLink{CPURL: cpURL, DaemonID: out.Daemon.ID, Secret: out.Secret,
		LinkedAt: time.Now().UTC().Format(time.RFC3339), RelayTokenID: out.Relay.Record.ID}
	d.cloudMu.Lock()
	d.cloudLink = link
	d.cloudMu.Unlock()
	// Install the CP-minted org-scoped relay token — relayed requests
	// present it, so CP traffic is real scoped traffic on this daemon.
	if out.Relay.Record.ID != "" {
		d.installScopedToken(out.Relay.Record)
	}
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "cloud_linked", Detail: "daemon_id=" + link.DaemonID})
	return link, nil
}

// installScopedToken inserts a CP-pushed TokenRecord (already hashed —
// the daemon never sees the plaintext relay secret).
func (d *Daemon) installScopedToken(rec TokenRecord) {
	rec.Relay = true
	// Relay credentials are org-scoped by contract — a wildcard or empty
	// OrgScope in a CP response would mint daemon-admin from thin air.
	if rec.OrgScope == "" || rec.OrgScope == "*" {
		d.audit.Record(AuditEvent{Type: "relay_token_rejected",
			Detail: "org_scope=" + rec.OrgScope})
		return
	}
	d.tokensMu.Lock()
	if d.tokens == nil {
		d.tokens = make(map[string]TokenRecord)
	}
	// A fresh link supersedes any prior relay credential — revoking here
	// keeps a stale cp-relay token from outliving its link.
	for id, t := range d.tokens {
		if t.Relay {
			t.Revoked = true
			d.tokens[id] = t
		}
	}
	d.tokens[rec.ID] = rec
	d.tokensMu.Unlock()
}

// CloudUnlink forgets the link and stops the tunnel loop.
func (d *Daemon) CloudUnlink() {
	d.cloudMu.Lock()
	link := d.cloudLink
	d.cloudLink = nil
	d.cloudMu.Unlock()
	if link != nil {
		// Revoke the CP-minted relay credential and tell the CP to drop
		// the daemon record — otherwise the daemon secret stays valid on
		// the CP and the relay token stays valid here.
		if link.RelayTokenID != "" {
			_ = d.RevokeToken(link.RelayTokenID)
		}
		d.revokeCPDaemon(link)
	}
	d.StopTunnel()
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "cloud_unlinked"})
}

// revokeCPDaemon asks the CP to delete this daemon's registration —
// best-effort; unlink must succeed even when the CP is unreachable.
func (d *Daemon) revokeCPDaemon(link *CloudLink) {
	req, err := http.NewRequest(http.MethodDelete,
		link.CPURL+"/v1/daemons/"+link.DaemonID, nil)
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+link.DaemonID+":"+link.Secret)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

// CloudLinkState reports link status for `cloud status`.
func (d *Daemon) CloudLinkState() *CloudLink {
	d.cloudMu.Lock()
	defer d.cloudMu.Unlock()
	return d.cloudLink
}

// cloudLinkSnapshot returns a copy safe to serialize after the lock is
// released — the live struct's fields mutate under cloudMu.
func (d *Daemon) cloudLinkSnapshot() *CloudLink {
	d.cloudMu.Lock()
	defer d.cloudMu.Unlock()
	if d.cloudLink == nil {
		return nil
	}
	cp := *d.cloudLink
	if d.cloudLink.ManagedBucket != nil {
		mb := *d.cloudLink.ManagedBucket
		cp.ManagedBucket = &mb
	}
	return &cp
}

// SetServeContext records the daemon-process lifecycle context so an
// API-triggered `cloud link` can start the tunnel bound to process
// lifetime rather than the request's.
func (d *Daemon) SetServeContext(ctx context.Context) {
	d.cloudMu.Lock()
	d.serveCtx = ctx
	d.cloudMu.Unlock()
}

// SetMCPHandler mounts a streamable-HTTP MCP endpoint at /mcp on the
// daemon's mux — the caller (serve mode) builds it over the agent package
// so the daemon package keeps no dependency on the MCP SDK.
func (d *Daemon) SetMCPHandler(h http.Handler) {
	d.mcpHandler.Store(&h)
}

func (d *Daemon) tunnelParentCtx() context.Context {
	d.cloudMu.Lock()
	defer d.cloudMu.Unlock()
	if d.serveCtx != nil {
		return d.serveCtx
	}
	return context.Background()
}

// handleGetCloudLink reports link state — secret-free by construction.
func (d *Daemon) handleGetCloudLink(w http.ResponseWriter, r *http.Request) {
	link := d.CloudLinkState()
	if link == nil {
		writeHTTPJSON(w, http.StatusOK, map[string]any{"linked": false})
		return
	}
	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"linked": true, "daemon_id": link.DaemonID,
		"cp_url": link.CPURL, "linked_at": link.LinkedAt,
		"managed_bucket": link.ManagedBucket != nil,
	})
}

// handlePostCloudLink exchanges a pairing code on a running daemon and
// starts the tunnel immediately — previously `cloud link` wrote state
// only, so a running daemon needed a restart to pick the link up.
func (d *Daemon) handlePostCloudLink(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CPURL string `json:"cp_url"`
		Code  string `json:"code"`
		Label string `json:"label"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeHTTPError(w, http.StatusBadRequest, "bad json: "+err.Error())
		return
	}
	link, err := d.CloudRegister(r.Context(), body.CPURL, body.Code, body.Label)
	if err != nil {
		writeHTTPError(w, http.StatusBadGateway, err.Error())
		return
	}
	go d.StartTunnel(d.tunnelParentCtx())
	writeHTTPJSON(w, http.StatusOK, map[string]any{
		"linked": true, "daemon_id": link.DaemonID, "cp_url": link.CPURL,
	})
}

// handleDeleteCloudLink unlinks a running daemon (stops the tunnel).
func (d *Daemon) handleDeleteCloudLink(w http.ResponseWriter, r *http.Request) {
	d.CloudUnlink()
	writeHTTPJSON(w, http.StatusOK, map[string]any{"linked": false})
}

// StartTunnel runs the long-poll relay loop in the background. Idempotent
// — a second call while running is a no-op.
func (d *Daemon) StartTunnel(ctx context.Context) {
	if !d.tunnelRunning.CompareAndSwap(false, true) {
		return
	}
	go d.tunnelLoop(ctx)
}

// StopTunnel cancels the running tunnel loop (poll waits out its interval).
func (d *Daemon) StopTunnel() {
	if cancel := d.tunnelCancel.Swap(nil); cancel != nil {
		(*cancel)()
	}
	d.tunnelRunning.Store(false)
}

func (d *Daemon) tunnelLoop(ctx context.Context) {
	defer d.tunnelRunning.Store(false)
	d.cloudMu.Lock()
	link := d.cloudLink
	d.cloudMu.Unlock()
	if link == nil {
		return
	}
	inner, cancel := context.WithCancel(ctx)
	defer cancel()
	d.tunnelCancel.Store(&cancel)
	defer d.tunnelCancel.CompareAndSwap(&cancel, nil)

	client := &http.Client{Timeout: 40 * time.Second}
	handler := d.Handler()
	backoff := time.Second
	// Tasks run concurrently (bounded): a synchronous deploy or source
	// upload can legitimately hold a task for minutes — sequential
	// execution would starve every other relayed call behind it.
	taskSem := make(chan struct{}, 4)
	go d.resyncBindingsLoop(inner)
	go d.fetchManagedBucketLoop(inner)
	go d.replicaReportLoop(inner)
	go d.fetchReplicaAssignmentsLoop(inner)

	for {
		if inner.Err() != nil {
			return
		}
		d.cloudMu.Lock()
		cur := d.cloudLink
		d.cloudMu.Unlock()
		if cur == nil {
			return // unlinked mid-run
		}

		task, err := pollTask(inner, client, cur)
		if err != nil {
			if inner.Err() != nil {
				return
			}
			d.audit.Record(AuditEvent{Type: "tunnel_error", Detail: err.Error()})
			select {
			case <-inner.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		if task == nil {
			continue // long-poll timeout — poll again
		}
		select {
		case taskSem <- struct{}{}:
		case <-inner.Done():
			return
		}
		go func(task *cpTask, link *CloudLink) {
			defer func() { <-taskSem }()
			res := d.executeTask(handler, task)
			if err := postResult(inner, client, link, res); err != nil && inner.Err() == nil {
				d.audit.Record(AuditEvent{Type: "tunnel_error",
					Detail: "respond " + task.ID + ": " + err.Error()})
			}
		}(task, cur)
	}
}

func pollTask(ctx context.Context, client *http.Client, link *CloudLink) (*cpTask, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		link.CPURL+"/v1/tunnel/poll?wait_ms=25000", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+link.DaemonID+":"+link.Secret)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("poll status %d", resp.StatusCode)
	}
	var task cpTask
	if err := json.NewDecoder(resp.Body).Decode(&task); err != nil {
		return nil, err
	}
	return &task, nil
}

// reportEvent posts a daemon→CP event (best-effort, drop on failure).
func (d *Daemon) reportEvent(kind string, payload map[string]string) {
	d.cloudMu.Lock()
	link := d.cloudLink
	d.cloudMu.Unlock()
	if link == nil {
		return
	}
	body, _ := json.Marshal(struct {
		Kind   string            `json:"kind"`
		Repo   string            `json:"repo,omitempty"`
		Action string            `json:"action,omitempty"`
		Extra  map[string]string `json:"extra,omitempty"`
	}{Kind: kind, Repo: payload["repo"], Action: payload["action"], Extra: payload})
	req, err := http.NewRequest(http.MethodPost, link.CPURL+"/v1/tunnel/events", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+link.DaemonID+":"+link.Secret)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

// repoClaimProof is the daemon's webhook-secret attestation for a repo
// claim: hex(HMAC-SHA256(secret, "smallcloud:repo-claim:"+repo)). The CP
// stores it per claimant and fails closed when claimants disagree — a
// squatter without the repo's webhook secret cannot reproduce the real
// owner's proof. Empty when no webhook secret is configured (such a
// daemon cannot verify deliveries anyway).
func repoClaimProof(repo string) string {
	secret := os.Getenv("SMALLCLOUD_GITHUB_WEBHOOK_SECRET")
	if secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("smallcloud:repo-claim:"))
	mac.Write([]byte(strings.ToLower(strings.TrimSpace(repo))))
	return hex.EncodeToString(mac.Sum(nil))
}

// reportBinding notifies CP of a repo binding change — drives the CP
// webhook relay's repo index.
func (d *Daemon) reportBinding(repo, action string) {
	go d.reportEvent("binding", map[string]string{
		"repo": repo, "action": action, "proof": repoClaimProof(repo),
	})
}

// fetchManagedBucketLoop pulls the org's CP-provisioned replica bucket,
// retrying until it lands — a single-shot fetch meant a CP hiccup at
// tunnel start left deploys without a managed replica_url until the
// next StartTunnel.
func (d *Daemon) fetchManagedBucketLoop(ctx context.Context) {
	for {
		if d.fetchManagedBucket() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

// fetchManagedBucket attempts one bucket pull — true when the managed
// bucket is (now or already) provisioned.
func (d *Daemon) fetchManagedBucket() bool {
	if link := d.CloudLinkState(); link != nil && link.ManagedBucket != nil {
		return true
	}
	d.cloudMu.Lock()
	link := d.cloudLink
	d.cloudMu.Unlock()
	if link == nil {
		return true // unlinked — nothing to retry
	}
	req, err := http.NewRequest(http.MethodGet, link.CPURL+"/v1/daemons/bucket", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+link.DaemonID+":"+link.Secret)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return false
	}
	defer resp.Body.Close()
	var out struct {
		Bucket struct {
			Bucket    string `json:"bucket"`
			Region    string `json:"region"`
			Endpoint  string `json:"endpoint"`
			AccessKey string `json:"access_key"`
			SecretKey string `json:"secret_key"`
		} `json:"bucket"`
		OrgName string `json:"org_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Bucket.Bucket == "" {
		return false
	}
	d.cloudMu.Lock()
	if d.cloudLink != nil {
		d.cloudLink.ManagedBucket = &ManagedBucketCreds{
			Bucket:    out.Bucket.Bucket,
			OrgName:   out.OrgName,
			Region:    out.Bucket.Region,
			Endpoint:  out.Bucket.Endpoint,
			AccessKey: out.Bucket.AccessKey,
			SecretKey: out.Bucket.SecretKey,
		}
	}
	d.cloudMu.Unlock()
	d.persistNow()
	d.audit.Record(AuditEvent{Type: "managed_bucket_provisioned", Detail: out.Bucket.Bucket})
	return true
}

// managedReplicaURL renders the managed-bucket replica destination for
// an app, or "" when no managed bucket is provisioned.
func (d *Daemon) managedReplicaURL(orgID, appName string) string {
	d.cloudMu.Lock()
	link := d.cloudLink
	d.cloudMu.Unlock()
	if link == nil || link.ManagedBucket == nil {
		return ""
	}
	org := link.ManagedBucket.OrgName
	if org == "" {
		org = orgID
	}
	u := fmt.Sprintf("s3://%s/%s/%s", link.ManagedBucket.Bucket, org, appName)
	// Mirror cp.ManagedBucket.ReplicaURLFor — S3-compatible endpoints
	// carry connection params in the litestream replica URL query.
	q := url.Values{}
	if link.ManagedBucket.Endpoint != "" {
		q.Set("endpoint", link.ManagedBucket.Endpoint)
		q.Set("force-path-style", "true")
	}
	if link.ManagedBucket.Region != "" {
		q.Set("region", link.ManagedBucket.Region)
	}
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

// managedCredsFor returns the managed-bucket credential pair only when
// replicaURL is exactly this app's managed destination. The sc-managed
// bucket is shared across orgs, so a prefix match would hand this org's
// credentials to a foreign <org>/<app> path chosen by the tenant.
func (d *Daemon) managedCredsFor(orgID, appName, replicaURL string) (access, secret string) {
	if replicaURL == "" || replicaURL != d.managedReplicaURL(orgID, appName) {
		return "", ""
	}
	return d.managedReplicaCreds()
}

// managedReplicaCreds returns the managed-bucket credential pair for the
// replica's yml, or empty strings.
func (d *Daemon) managedReplicaCreds() (access, secret string) {
	d.cloudMu.Lock()
	defer d.cloudMu.Unlock()
	if d.cloudLink == nil || d.cloudLink.ManagedBucket == nil {
		return "", ""
	}
	return d.cloudLink.ManagedBucket.AccessKey, d.cloudLink.ManagedBucket.SecretKey
}

// resyncBindingsLoop re-reports the daemon's repo bindings to CP on tunnel
// start and every resyncBindingsInterval — per-event reports are best-effort
// and a missed one previously lasted until the next StartTunnel. The
// snapshot carries the full set so CP can drop stale entries for this
// daemon too (a binding removed while CP was unreachable).
func (d *Daemon) resyncBindingsLoop(ctx context.Context) {
	report := func() {
		d.bindingsMu.RLock()
		repos := make([]string, 0, len(d.bindings))
		for repo := range d.bindings {
			repos = append(repos, repo)
		}
		d.bindingsMu.RUnlock()
		d.reportBindingsSnapshot(repos)
	}
	report()
	ticker := time.NewTicker(resyncBindingsInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			report()
		}
	}
}

const resyncBindingsInterval = 2 * time.Minute

// maxTaskResponseBytes caps a relayed task's response body — the CP side
// decodes results up to ~12MiB on the wire (base64-inflated JSON), so 8MiB
// raw keeps every deliverable response inside that bound.
const maxTaskResponseBytes = 8 << 20

// reportBindingsSnapshot posts the daemon's full repo set; CP replaces
// this daemon's repo-index entries wholesale.
func (d *Daemon) reportBindingsSnapshot(repos []string) {
	d.cloudMu.Lock()
	link := d.cloudLink
	d.cloudMu.Unlock()
	if link == nil {
		return
	}
	proofs := make(map[string]string, len(repos))
	for _, repo := range repos {
		if p := repoClaimProof(repo); p != "" {
			proofs[repo] = p
		}
	}
	body, _ := json.Marshal(struct {
		Kind   string            `json:"kind"`
		Repos  []string          `json:"repos"`
		Proofs map[string]string `json:"proofs,omitempty"`
	}{Kind: "bindings_snapshot", Repos: repos, Proofs: proofs})
	req, err := http.NewRequest(http.MethodPost, link.CPURL+"/v1/tunnel/events", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+link.DaemonID+":"+link.Secret)
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

// executeTask runs the relayed request through the daemon's own handler —
// the daemon sees an ordinary local request; scope enforcement inside the
// handler applies to the CP-minted token the task may carry.
func (d *Daemon) executeTask(handler http.Handler, task *cpTask) (res cpResult) {
	res = cpResult{ID: task.ID, Headers: map[string]string{}}
	// A panicking handler must not kill the tunnel loop — relayed tasks
	// reach tenant-triggered routes, so recover and report a 500.
	defer func() {
		if rec := recover(); rec != nil {
			res = cpResult{ID: task.ID, Headers: map[string]string{},
				Status: http.StatusInternalServerError,
				Body:   []byte(`{"error":"internal handler panic"}`)}
			d.audit.Record(AuditEvent{Type: "tunnel_task_panic",
				Detail: fmt.Sprintf("task=%s panic=%v", task.ID, rec)})
		}
	}()
	req, err := http.NewRequest(task.Method, task.Path, bytes.NewReader(task.Body))
	if err != nil {
		res.Error = err.Error()
		return res
	}
	for k, v := range task.Headers {
		req.Header.Set(k, v)
	}
	// Relayed tasks arrive with no RemoteAddr — without a key the rate
	// limiter buckets every org's tunnel traffic into one shared ""
	// bucket (cross-tenant starvation, and chunked uploads 429 mid-PUT).
	// Derive a stable per-credential synthetic IP so each token gets its
	// own bucket; unauthenticated tasks share a single "tunnel" bucket.
	sum := sha256.Sum256([]byte(req.Header.Get("Authorization")))
	req.RemoteAddr = fmt.Sprintf("10.%d.%d.%d:0", sum[0], sum[1], sum[2])
	rec := newBoundedRecorder()
	handler.ServeHTTP(rec, req)
	res.Status = rec.status
	for k := range rec.header {
		res.Headers[k] = rec.header.Get(k)
	}
	res.Body = rec.buf.Bytes()
	if rec.overflow {
		// The CP relay cannot deliver larger bodies — fail loudly instead
		// of shipping a truncated response the caller can't parse.
		res.Status = http.StatusInternalServerError
		res.Body = []byte(`{"error":"response exceeds relay size limit"}`)
	}
	return res
}

// boundedRecorder caps buffered response bodies at maxTaskResponseBytes —
// httptest.ResponseRecorder would buffer the full body in memory before
// the size check ever ran.
type boundedRecorder struct {
	header   http.Header
	buf      bytes.Buffer
	status   int
	overflow bool
}

func newBoundedRecorder() *boundedRecorder {
	return &boundedRecorder{header: http.Header{}, status: http.StatusOK}
}

func (b *boundedRecorder) Header() http.Header { return b.header }

func (b *boundedRecorder) WriteHeader(code int) { b.status = code }

func (b *boundedRecorder) Write(p []byte) (int, error) {
	if b.buf.Len() < int(maxTaskResponseBytes) {
		room := int(maxTaskResponseBytes) - b.buf.Len()
		if len(p) > room {
			b.buf.Write(p[:room])
			b.overflow = true
		} else {
			b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.overflow = true
	}
	return len(p), nil
}

func postResult(ctx context.Context, client *http.Client, link *CloudLink, res cpResult) error {
	body, _ := json.Marshal(res)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		link.CPURL+"/v1/tunnel/respond", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+link.DaemonID+":"+link.Secret)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("respond status %d", resp.StatusCode)
	}
	return nil
}
