package daemon

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/creova-gif/smallcloud/pkg/config"
)

// PreviewMeta marks an app entry as an ephemeral preview of a parent app
// (EXP-D). Persisted in appMeta — the reaper rebuilds its schedule from
// ExpiresAt across restarts.
type PreviewMeta struct {
	ParentApp string    `json:"parent_app"`
	PreviewID string    `json:"preview_id"`
	ExpiresAt time.Time `json:"expires_at"`
	MaxUSD    float64   `json:"max_usd"`
}

var (
	ErrPreviewLimit    = errors.New("preview limit reached for app")
	ErrNoPreview       = errors.New("preview not found")
	ErrNestedPreview   = errors.New("previews cannot have previews")
	ErrPreviewConflict = errors.New("preview slug is already in use")
)

const (
	previewDefaultTTL    = 24 * time.Hour
	previewMaxTTL        = 7 * 24 * time.Hour
	previewDefaultMaxApp = 4
	previewShareOfCap    = 0.10
	previewDrainDefault  = 5 * time.Second
	previewDrainMax      = 300 * time.Second
)

// PreviewRequest is the POST /v1/preview contract.
type PreviewRequest struct {
	OrgID      string         `json:"org_id"`
	AppName    string         `json:"app_name"`
	PreviewID  string         `json:"preview_id,omitempty"`
	TTLSeconds int            `json:"ttl_seconds,omitempty"`
	MaxUSD     float64        `json:"max_usd,omitempty"`
	ReleaseID  string         `json:"release_id,omitempty"`
	SourceRef  string         `json:"source_ref,omitempty"`
	Config     *config.Config `json:"config,omitempty"`
}

type PreviewResult struct {
	PreviewID string    `json:"preview_id"`
	Slug      string    `json:"slug"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// PreviewSlug derives the preview's app slug: <parent>-p<id>, bounded to
// the 62-char slug ceiling (parent truncated to 45 + "-p" + 6-15 id).
func PreviewSlug(parent, previewID string) string {
	if len(parent) > 45 {
		parent = parent[:45]
	}
	parent = strings.TrimRight(parent, "-_")
	return parent + "-p" + previewID
}

func newPreviewID() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b) // 6 chars
}

// previewDomain derives <slug>.preview.<base> where base is the parent's
// domain minus its first label (micro-crm.smallcloud.dev → slug.preview.smallcloud.dev).
func previewDomain(parentDomain, slug string) string {
	base := parentDomain
	if i := strings.Index(base, "."); i > 0 {
		base = base[i+1:]
	}
	return slug + ".preview." + base
}

// DeployPreview creates an ephemeral app entry under the parent's org.
// It funnels through DeployWithSource so budgets, routes, metering, and
// source resolution behave exactly like a normal deploy.
func (d *Daemon) DeployPreview(req PreviewRequest, now time.Time) (*PreviewResult, error) {
	if err := validateTenantSlugs(req.OrgID, req.AppName); err != nil {
		return nil, err
	}
	parentKey := tenantKey(req.OrgID, req.AppName)

	d.metaMu.RLock()
	parentMeta, hasParent := d.appMeta[parentKey]
	d.metaMu.RUnlock()
	if !hasParent {
		return nil, fmt.Errorf("%w for parent %s/%s", ErrNoRouteFound, req.OrgID, req.AppName)
	}
	if parentMeta.Preview != nil {
		return nil, ErrNestedPreview
	}

	previewID := strings.TrimSpace(req.PreviewID)
	if previewID == "" {
		previewID = newPreviewID()
	}
	if !config.IsValidSlug(previewID) || len(previewID) > 15 {
		return nil, fmt.Errorf("preview_id must be a slug of <=15 chars, got %q", previewID)
	}
	slug := PreviewSlug(req.AppName, previewID)

	// Serialize preview creation per parent: the live-count check and the
	// deploy below are otherwise a check-then-act race that lets
	// concurrent preview_deploy calls exceed SMALLCLOUD_PREVIEW_MAX_PER_APP.
	previewKey := tenantKey(req.OrgID, req.AppName)
	pv, _ := d.previewLocks.LoadOrStore(previewKey, &sync.Mutex{})
	pv.(*sync.Mutex).Lock()
	defer pv.(*sync.Mutex).Unlock()

	// The derived slug escapes the authorized target set — authorize() only
	// saw the parent app_name. Refuse to deploy onto a slug already owned
	// by a real app or a different preview, or a scoped token could
	// overwrite and later reap an app it was never scoped to.
	slugKey := tenantKey(req.OrgID, slug)
	d.metaMu.RLock()
	occupied, slugTaken := d.appMeta[slugKey]
	d.metaMu.RUnlock()
	if slugTaken && (occupied.Preview == nil ||
		occupied.Preview.ParentApp != req.AppName || occupied.Preview.PreviewID != previewID) {
		return nil, fmt.Errorf("%w: %s", ErrPreviewConflict, slug)
	}

	// Storm bound: count the parent's live previews.
	d.metaMu.RLock()
	live := 0
	for _, m := range d.appMeta {
		if m.OrgID == req.OrgID && m.Preview != nil && m.Preview.ParentApp == req.AppName {
			live++
		}
	}
	d.metaMu.RUnlock()
	maxPreviews := previewDefaultMaxApp
	if raw := strings.TrimSpace(os.Getenv("SMALLCLOUD_PREVIEW_MAX_PER_APP")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			maxPreviews = v
		}
	}
	if live >= maxPreviews {
		return nil, fmt.Errorf("%w: %s/%s already has %d previews", ErrPreviewLimit, req.OrgID, req.AppName, live)
	}

	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = previewDefaultTTL
	}
	if ttl > previewMaxTTL {
		ttl = previewMaxTTL
	}

	// Per-preview ceiling defaults to 10% of the parent's cap.
	parentState, _ := d.budget.State(req.OrgID, req.AppName)
	parentCap := parentState.MaxMonthlyUSD
	maxUSD := req.MaxUSD
	if maxUSD <= 0 {
		maxUSD = parentCap * previewShareOfCap
	}
	if parentCap > 0 && maxUSD > parentCap {
		maxUSD = parentCap
	}
	// Parent aggregate gate (EXP-D): deployWithSourceNS exempts preview
	// slugs from the aggregate check, so enforce it here — a parent
	// already at cap must not spawn more spend-bearing previews.
	if parentCap > 0 && d.aggregateSpend(req.OrgID, req.AppName) >= parentCap {
		return nil, fmt.Errorf("%w: parent %s/%s aggregate spend meets cap %.2f",
			ErrBudgetExceeded, req.OrgID, req.AppName, parentCap)
	}

	cfg := &config.Config{}
	if req.Config != nil {
		*cfg = *req.Config
	} else {
		cfg = cfgFromAppMeta(req.OrgID, req.AppName, "", parentMeta)
	}
	cfg.App.Name = slug
	cfg.App.OrgID = req.OrgID
	cfg.App.Domain = previewDomain(parentMeta.Domain, slug)
	if cfg.App.Healthcheck == "" {
		cfg.App.Healthcheck = "/healthz"
	}
	cfg.Budget.MaxMonthlyUSD = maxUSD
	if cfg.Budget.MaxMonthlyUSD <= 0 {
		cfg.Budget.MaxMonthlyUSD = 0.50 // floor when the parent has no cap
	}
	cfg.App.Port = 8000
	// The parent's replica destination must never be inherited: the
	// preview slug would run a second litestream writer against the
	// parent's replica path, interleaving generations from ephemeral
	// PR code with production data. Empty lets deployWithSourceNS
	// substitute this slug's own managed replica (or none for BYO).
	cfg.Storage.ReplicaURL = ""

	releaseID := req.ReleaseID
	sourceRef := req.SourceRef
	if sourceRef == "" {
		sourceRef = parentMeta.SourceRef // preview the running code
	}
	if releaseID == "" {
		// Key the release by content, not just preview ID — a
		// `synchronize` push must deploy new code, not hit
		// RELEASE_EXISTS on the first preview's inputs.
		sum := sha256.Sum256([]byte(sourceRef))
		releaseID = fmt.Sprintf("preview-%s-%x", previewID, sum[:4])
	}

	if _, err := d.deployWithSourceNS(cfg, releaseID, sourceRef, req.OrgID, req.AppName); err != nil {
		return nil, err
	}

	d.metaMu.Lock()
	if m, ok := d.appMeta[tenantKey(req.OrgID, slug)]; ok {
		m.Preview = &PreviewMeta{
			ParentApp: req.AppName,
			PreviewID: previewID,
			ExpiresAt: now.Add(ttl).UTC(),
			MaxUSD:    maxUSD,
		}
		// A private parent's preview must stay behind the same gate —
		// the slug is new so deployWithSourceNS had no prevMeta to
		// inherit visibility from, and an empty value renders public.
		m.Visibility = parentMeta.Visibility
		d.appMeta[tenantKey(req.OrgID, slug)] = m
	}
	d.metaMu.Unlock()
	d.persistNow()

	d.audit.Record(AuditEvent{
		Type:    "preview_deploy",
		OrgID:   req.OrgID,
		AppName: req.AppName,
		Detail:  fmt.Sprintf("preview %s → %s (ttl %s)", slug, cfg.App.Domain, ttl),
	})

	return &PreviewResult{
		PreviewID: previewID,
		Slug:      slug,
		URL:       "https://" + cfg.App.Domain,
		ExpiresAt: now.Add(ttl).UTC(),
	}, nil
}

// rollupPreviewSpend folds a deleted preview's accrued spend into its
// parent's ledger before the preview state is dropped — OrgSummary sums
// over live states only, so deleting without rollup would launder the
// spend out of org totals and cap enforcement. Same-billing-month only;
// a stale-month remainder is discarded with the state.
func (d *Daemon) rollupPreviewSpend(orgID, slug, parentApp string) {
	// Every path below mutates the budget ledger — persist immediately so
	// a crash can't resurrect the preview's spend as laundered org total.
	defer d.persistNow()
	st, ok := d.budget.State(orgID, slug)
	if !ok || st.CurrentUSD <= 0 {
		d.budget.DeleteAppState(orgID, slug)
		return
	}
	pst, ok := d.budget.State(orgID, parentApp)
	if !ok || pst.BillingMonth != st.BillingMonth {
		d.budget.DeleteAppState(orgID, slug)
		return
	}
	// RecordSpend applies the delta and fires the parent's halt path if
	// the aggregate now exceeds its cap — the correct enforcement.
	_, _ = d.budget.RecordSpend(orgID, parentApp, st.CurrentUSD)
	d.budget.DeleteAppState(orgID, slug)
}

// ListPreviews returns the live previews of an app.
func (d *Daemon) ListPreviews(orgID, appName string) []PreviewResult {
	d.metaMu.RLock()
	defer d.metaMu.RUnlock()
	var out []PreviewResult
	for _, m := range d.appMeta {
		if m.OrgID != orgID || m.Preview == nil || m.Preview.ParentApp != appName {
			continue
		}
		out = append(out, PreviewResult{
			PreviewID: m.Preview.PreviewID,
			Slug:      m.AppName,
			URL:       "https://" + m.Domain,
			ExpiresAt: m.Preview.ExpiresAt,
		})
	}
	return out
}

// DeletePreview removes one preview by id or slug — drain-free manual path.
func (d *Daemon) DeletePreview(orgID, appName, previewID string) error {
	slug := ""
	d.metaMu.RLock()
	for _, m := range d.appMeta {
		if m.OrgID == orgID && m.Preview != nil && m.Preview.ParentApp == appName &&
			(m.Preview.PreviewID == previewID || m.AppName == previewID) {
			slug = m.AppName
			break
		}
	}
	d.metaMu.RUnlock()
	if slug == "" {
		return fmt.Errorf("%w: %q under %s/%s", ErrNoPreview, previewID, orgID, appName)
	}
	if err := d.DeleteApp(orgID, slug); err != nil {
		return err
	}
	d.rollupPreviewSpend(orgID, slug, appName)
	d.audit.Record(AuditEvent{
		Type:    "preview_delete",
		OrgID:   orgID,
		AppName: appName,
		Detail:  "preview " + slug,
	})
	return nil
}

// reapPreviews scans for expired previews every tick. Past-due entries
// reap on first scan — a restart never orphans a preview.
func (d *Daemon) reapPreviews(now time.Time, drain time.Duration) {
	if drain < 0 {
		drain = 0
	}
	if drain > previewDrainMax {
		drain = previewDrainMax
	}
	type expired struct{ org, slug, parent string }
	var due []expired
	d.metaMu.RLock()
	for _, m := range d.appMeta {
		if m.Preview != nil && !m.Preview.ExpiresAt.After(now) {
			due = append(due, expired{m.OrgID, m.AppName, m.Preview.ParentApp})
		}
	}
	d.metaMu.RUnlock()
	for _, e := range due {
		// Drain-then-teardown: halt keeps the route but stops traffic,
		// drain window lets in-flight requests settle, then delete.
		d.router.HaltRoute(e.org, e.slug)
		if drain > 0 {
			time.Sleep(drain)
		}
		if err := d.DeleteApp(e.org, e.slug); err != nil {
			continue
		}
		d.rollupPreviewSpend(e.org, e.slug, e.parent)
		d.audit.Record(AuditEvent{
			Type:    "preview_expired",
			OrgID:   e.org,
			AppName: e.parent,
			Detail:  "preview " + e.slug + " reaped",
		})
	}
}

// StartPreviewReaper runs the TTL loop until ctx cancels (serve mode).
func (d *Daemon) StartPreviewReaper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	drain := previewDrainDefault
	if raw := strings.TrimSpace(os.Getenv("SMALLCLOUD_PREVIEW_DRAIN")); raw != "" {
		if v, err := time.ParseDuration(raw); err == nil {
			drain = v
		}
	}
	d.reapPreviews(time.Now().UTC(), 0) // boot pass: reap past-due
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			d.reapPreviews(now.UTC(), drain)
		}
	}
}

// aggregateSpend = spend(key) + Σ spend(preview children of key).
func (d *Daemon) aggregateSpend(orgID, appName string) float64 {
	parent, _ := d.budget.State(orgID, appName)
	total := parent.CurrentUSD
	d.metaMu.RLock()
	defer d.metaMu.RUnlock()
	for _, m := range d.appMeta {
		if m.OrgID == orgID && m.Preview != nil && m.Preview.ParentApp == appName {
			st, _ := d.budget.State(orgID, m.AppName)
			total += st.CurrentUSD
		}
	}
	return total
}

// previewChildrenOf returns the app names of preview children of parent.
func (d *Daemon) previewChildrenOf(orgID, parentApp string) []string {
	d.metaMu.RLock()
	defer d.metaMu.RUnlock()
	var out []string
	for _, m := range d.appMeta {
		if m.OrgID == orgID && m.Preview != nil && m.Preview.ParentApp == parentApp {
			out = append(out, m.AppName)
		}
	}
	return out
}

// previewParentOf returns the parent key if key's meta is a preview.
func (d *Daemon) previewParentOf(key string) (parentOrg, parentApp string, ok bool) {
	d.metaMu.RLock()
	defer d.metaMu.RUnlock()
	if m, found := d.appMeta[key]; found && m.Preview != nil {
		return m.OrgID, m.Preview.ParentApp, true
	}
	return "", "", false
}
