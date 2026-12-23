package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ReleaseColor string

const (
	ColorBlue  ReleaseColor = "blue"
	ColorGreen ReleaseColor = "green"
)

type ProxyApplier interface {
	ApplyConfig(domain, caddyfile string) error
}

type NoopApplier struct{}

func (NoopApplier) ApplyConfig(_, _ string) error {
	return nil
}

type HTTPAdminApplier struct {
	AdminURL string
	Client   *http.Client
}

func (a HTTPAdminApplier) ApplyConfig(_ string, caddyfile string) error {
	client := a.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	endpoint := strings.TrimRight(a.AdminURL, "/")
	body := []byte(caddyfile)
	contentType := "text/caddyfile"
	if strings.TrimSpace(caddyfile) == "" {
		// An empty route table renders to an empty Caddyfile, which the
		// caddyfile adapter rejects with EOF. Load an empty apps map as
		// JSON instead, preserving the running admin/logging config — a
		// bare {"apps":{}} would reset the admin endpoint to its :2019
		// default and strand non-default admin listeners.
		cfg, err := a.emptyAppsConfig(client, endpoint)
		if err != nil {
			return err
		}
		body = cfg
		contentType = "application/json"
	}
	if contentType == "text/caddyfile" {
		// /load replaces the whole config, so a bare site list resets
		// the admin endpoint to its :2019 default — stranding any
		// non-default admin listener (e.g. an isolated second Caddy).
		// Pin it in a global options block instead.
		if dir := a.adminDirective(); dir != "" {
			body = []byte(dir + string(body))
		}
	}
	req, err := http.NewRequest(http.MethodPost, endpoint+"/load", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build caddy admin request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("apply caddy config: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("caddy admin rejected config (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// adminDirective renders the Caddyfile global-options block pinning the
// admin listener to this applier's endpoint. Returns "" when AdminURL
// carries no host (unparseable or unset) — the adapter then keeps its
// default, matching prior behavior.
func (a HTTPAdminApplier) adminDirective() string {
	u, err := url.Parse(a.AdminURL)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "2019")
	}
	return "{\n\tadmin " + host + "\n}\n"
}

// emptyAppsConfig fetches the running config and returns it with the apps
// map emptied, so an empty route table unloads every site without touching
// admin, logging, or TLS automation settings.
func (a HTTPAdminApplier) emptyAppsConfig(client *http.Client, endpoint string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, endpoint+"/config/", nil)
	if err != nil {
		return nil, fmt.Errorf("build caddy config read: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("read caddy config for empty route table: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("caddy admin config read failed (status %d)", resp.StatusCode)
	}
	var cfg map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decode caddy config: %w", err)
	}
	cfg["apps"] = map[string]any{}
	out, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("encode empty caddy config: %w", err)
	}
	return out, nil
}

type ReleaseRecord struct {
	ReleaseID  string       `json:"release_id"`
	Color      ReleaseColor `json:"color"`
	Upstream   string       `json:"upstream"`
	DeployedAt time.Time    `json:"deployed_at"`
}

const maxReleaseHistory = 5

type RouteEntry struct {
	OrgID            string       `json:"org_id"`
	AppName          string       `json:"app_name"`
	Domain           string       `json:"domain"`
	ActiveColor      ReleaseColor `json:"active_color"`
	ActiveReleaseID  string       `json:"active_release_id"`
	ActiveUpstream   string       `json:"active_upstream"`
	StandbyColor     ReleaseColor `json:"standby_color"`
	StandbyReleaseID string       `json:"standby_release_id"`
	StandbyUpstream  string       `json:"standby_upstream"`
	CanaryWeight     int          `json:"canary_weight,omitempty"`
	// ReadUpstream is the edge read-replica upstream rendered into a
	// GET/HEAD-only route (edge read replicas P2). Populated per-render
	// by the read-replica provider — never persisted, since the replica
	// port is re-allocated on every daemon boot.
	ReadUpstream string `json:"-"`
	// SteerUpstream is the CP-directed failover proxy target (edge
	// replicas P3c, ADR-017): when set, every request reverse-proxies
	// to it regardless of method — the local writer was demoted and
	// the promoted node owns the domain now. Persisted with the route
	// so steering survives daemon restarts; a fresh SwapRoute clears it.
	SteerUpstream string          `json:"steer_upstream,omitempty"`
	Halted        bool            `json:"halted"`
	Private       bool            `json:"private,omitempty"`
	UpdatedAt     time.Time       `json:"updated_at"`
	History       []ReleaseRecord `json:"history,omitempty"`
}

func appendReleaseHistory(history []ReleaseRecord, rec ReleaseRecord) []ReleaseRecord {
	next := make([]ReleaseRecord, 0, len(history)+1)
	next = append(next, history...)
	next = append(next, rec)
	if len(next) > maxReleaseHistory {
		next = next[len(next)-maxReleaseHistory:]
	}
	out := make([]ReleaseRecord, len(next))
	copy(out, next)
	return out
}

func cloneRouteEntry(entry RouteEntry) RouteEntry {
	if entry.History != nil {
		hist := make([]ReleaseRecord, len(entry.History))
		copy(hist, entry.History)
		entry.History = hist
	}
	return entry
}

type CaddyRouter struct {
	mu            sync.RWMutex
	routes        map[string]*RouteEntry
	applier       ProxyApplier
	healthPathFn  func(orgID, appName string) string
	privateFn     func(orgID, appName string) bool
	readReplicaFn func(orgID, appName string) (upstream string, ok bool)
	gateAddr      string
	lastGoodFn    func(caddyfile string)
	applyErrFn    func(err error)
	accessLogDir  string
}

func NewCaddyRouter() *CaddyRouter {
	return NewCaddyRouterWithApplier(NoopApplier{})
}

func NewCaddyRouterWithApplier(applier ProxyApplier) *CaddyRouter {
	if applier == nil {
		applier = NoopApplier{}
	}
	return &CaddyRouter{
		routes:  make(map[string]*RouteEntry),
		applier: applier,
	}
}

func (r *CaddyRouter) SetApplier(applier ProxyApplier) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if applier == nil {
		applier = NoopApplier{}
	}
	r.applier = applier
}

// SetHealthPathProvider lets the daemon supply per-app healthcheck paths
// (from appMeta) for the full-table render.
func (r *CaddyRouter) SetHealthPathProvider(fn func(orgID, appName string) string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.healthPathFn = fn
}

// SetLastGoodWriter registers a callback invoked with the rendered table
// after every successful apply; the daemon persists it as the last-good
// snapshot for post-crash recovery.
// SetPrivateProvider lets the daemon mark apps whose routes must be gated
// behind share-token auth (EXP-H managed app authentication).
func (r *CaddyRouter) SetPrivateProvider(fn func(orgID, appName string) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.privateFn = fn
}

// SetGateAddr sets the host:port the emitted forward_auth directive targets —
// the daemon's own listener, where /v1/gate/{org}/{app} validates share
// tokens. Only loopback/reachable addrs make sense; Caddy runs on this host.
func (r *CaddyRouter) SetGateAddr(addr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gateAddr = addr
}

// SetReadReplicaProvider supplies the edge read-replica upstream for an
// app when its replica is eligible to serve reads (serving + within lag
// bound). The daemon owns the lag decision; the router only renders.
func (r *CaddyRouter) SetReadReplicaProvider(fn func(orgID, appName string) (string, bool)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.readReplicaFn = fn
}

func (r *CaddyRouter) SetLastGoodWriter(fn func(caddyfile string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastGoodFn = fn
}

// SetApplyErrorHandler reports /load failures on paths that cannot return
// an error to their caller (HaltRoute, DeleteRoute) — without it a failed
// apply leaves the previous Caddy config live with no signal.
func (r *CaddyRouter) SetApplyErrorHandler(fn func(err error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.applyErrFn = fn
}

func (r *CaddyRouter) reportApplyErr(err error) {
	if err != nil && r.applyErrFn != nil {
		r.applyErrFn(err)
	}
}

// SetAccessLogDir enables per-site JSON access logs in rendered blocks
// (EXP-G2). Takes effect on the next apply; pair with Reapply for immediate.
func (r *CaddyRouter) SetAccessLogDir(dir string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accessLogDir = dir
}

// Reapply re-renders and applies the current route table — used after
// config-affecting changes (access-log dir) so they take effect without
// waiting for the next route mutation.
func (r *CaddyRouter) Reapply() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.applyTableLocked()
}

// applyTableLocked renders the complete route table and applies it atomically.
// /load replaces Caddy's whole config, so applying a single entry would wipe
// every other app's routes. Caller holds r.mu; applies serialize under it.
func (r *CaddyRouter) applyTableLocked() error {
	entries := make([]RouteEntry, 0, len(r.routes))
	healthPaths := make(map[string]string, len(r.routes))
	for _, e := range r.routes {
		entries = append(entries, *e)
		if r.healthPathFn != nil {
			if hp := r.healthPathFn(e.OrgID, e.AppName); hp != "" {
				healthPaths[tenantKey(e.OrgID, e.AppName)] = hp
			}
		}
		if r.privateFn != nil && r.privateFn(e.OrgID, e.AppName) {
			entries[len(entries)-1].Private = true
		}
		if r.readReplicaFn != nil {
			if up, ok := r.readReplicaFn(e.OrgID, e.AppName); ok && up != "" {
				entries[len(entries)-1].ReadUpstream = up
			}
		}
	}
	table := renderRouteTable(entries, healthPaths, r.accessLogDir, r.gateAddr)
	if err := r.applier.ApplyConfig("", table); err != nil {
		return err
	}
	if r.lastGoodFn != nil {
		r.lastGoodFn(table)
	}
	return nil
}

func (r *CaddyRouter) SwapRoute(orgID, appName, domain, releaseID, upstream string) (RouteEntry, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return RouteEntry{}, err
	}
	if domain == "" || releaseID == "" || upstream == "" {
		return RouteEntry{}, errors.New("domain, releaseID, and upstream are required")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	key := tenantKey(orgID, appName)
	curr, exists := r.routes[key]
	var prevCopy RouteEntry
	if exists {
		prevCopy = *curr
	}
	now := time.Now().UTC()

	var next RouteEntry
	if !exists {
		next = RouteEntry{
			OrgID:           orgID,
			AppName:         appName,
			Domain:          domain,
			ActiveColor:     ColorBlue,
			ActiveReleaseID: releaseID,
			ActiveUpstream:  upstream,
			UpdatedAt:       now,
			History: appendReleaseHistory(nil, ReleaseRecord{
				ReleaseID:  releaseID,
				Color:      ColorBlue,
				Upstream:   upstream,
				DeployedAt: now,
			}),
		}
	} else {
		nextColor := ColorGreen
		if curr.ActiveColor == ColorGreen {
			nextColor = ColorBlue
		}
		next = RouteEntry{
			OrgID:            orgID,
			AppName:          appName,
			Domain:           domain,
			ActiveColor:      nextColor,
			ActiveReleaseID:  releaseID,
			ActiveUpstream:   upstream,
			StandbyColor:     curr.ActiveColor,
			StandbyReleaseID: curr.ActiveReleaseID,
			StandbyUpstream:  curr.ActiveUpstream,
			CanaryWeight:     0,
			Halted:           false,
			UpdatedAt:        now,
			History: appendReleaseHistory(curr.History, ReleaseRecord{
				ReleaseID:  releaseID,
				Color:      nextColor,
				Upstream:   upstream,
				DeployedAt: now,
			}),
		}
	}

	r.routes[key] = &next
	if err := r.applyTableLocked(); err != nil {
		if exists {
			restored := prevCopy
			r.routes[key] = &restored
		} else {
			delete(r.routes, key)
		}
		return RouteEntry{}, err
	}

	return cloneRouteEntry(next), nil
}

var (
	ErrNoRouteFound     = errors.New("no route registered")
	ErrNoStandbyRelease = errors.New("no standby release available to roll back")
)

func (r *CaddyRouter) Rollback(orgID, appName string) (RouteEntry, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return RouteEntry{}, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	key := tenantKey(orgID, appName)
	curr, exists := r.routes[key]
	if !exists {
		return RouteEntry{}, fmt.Errorf("%w for %s/%s", ErrNoRouteFound, orgID, appName)
	}
	if curr.Halted {
		return RouteEntry{}, ErrBudgetExceeded
	}
	if curr.StandbyReleaseID == "" || curr.StandbyUpstream == "" {
		return RouteEntry{}, fmt.Errorf("%w for %s/%s", ErrNoStandbyRelease, orgID, appName)
	}

	now := time.Now().UTC()
	prevCopy := *curr
	next := *curr
	next.ActiveColor, next.StandbyColor = curr.StandbyColor, curr.ActiveColor
	next.ActiveReleaseID, next.StandbyReleaseID = curr.StandbyReleaseID, curr.ActiveReleaseID
	next.ActiveUpstream, next.StandbyUpstream = curr.StandbyUpstream, curr.ActiveUpstream
	next.CanaryWeight = 0
	next.UpdatedAt = now
	next.History = appendReleaseHistory(curr.History, ReleaseRecord{
		ReleaseID:  next.ActiveReleaseID,
		Color:      next.ActiveColor,
		Upstream:   next.ActiveUpstream,
		DeployedAt: now,
	})

	r.routes[key] = &next
	if err := r.applyTableLocked(); err != nil {
		r.routes[key] = &prevCopy
		return RouteEntry{}, err
	}

	return cloneRouteEntry(next), nil
}

func (r *CaddyRouter) SetCanaryWeight(orgID, appName string, standbyPct int) (RouteEntry, error) {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return RouteEntry{}, err
	}
	if standbyPct < 0 || standbyPct > 100 {
		return RouteEntry{}, errors.New("canary weight must be between 0 and 100")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	key := tenantKey(orgID, appName)
	curr, exists := r.routes[key]
	if !exists {
		return RouteEntry{}, fmt.Errorf("%w for %s/%s", ErrNoRouteFound, orgID, appName)
	}
	if standbyPct > 0 && curr.StandbyUpstream == "" {
		return RouteEntry{}, errors.New("no standby upstream available for canary routing")
	}

	prevCopy := *curr
	curr.CanaryWeight = standbyPct
	curr.UpdatedAt = time.Now().UTC()

	if err := r.applyTableLocked(); err != nil {
		*curr = prevCopy
		return RouteEntry{}, err
	}

	return cloneRouteEntry(*curr), nil
}

func (r *CaddyRouter) HaltRoute(orgID, appName string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if curr, exists := r.routes[tenantKey(orgID, appName)]; exists {
		curr.Halted = true
		curr.UpdatedAt = time.Now().UTC()
		r.reportApplyErr(r.applyTableLocked())
	}
}

func (r *CaddyRouter) ResumeRoute(orgID, appName string) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	curr, exists := r.routes[tenantKey(orgID, appName)]
	if !exists {
		return nil
	}
	prev := *curr
	curr.Halted = false
	curr.UpdatedAt = time.Now().UTC()
	if err := r.applyTableLocked(); err != nil {
		*curr = prev
		return err
	}
	return nil
}

// SteerRoute points an existing route's traffic at a CP-directed
// upstream (ADR-017). The demoted node keeps the domain and proxies to
// the promoted writer instead of deleting the route — public traffic
// survives the failover. Requires an existing route: a node that never
// served the app has nothing to hand off. Idempotent.
func (r *CaddyRouter) SteerRoute(orgID, appName, upstream string) error {
	return r.steerRoute(orgID, appName, "", upstream)
}

// InstallSteerRoute is SteerRoute for a node whose route is already
// gone — a demotion that arrived without a steer addr deletes the
// route, and the steers-poll backstop (ADR-017) must be able to
// recreate it. The rebuilt entry carries only domain + steer target;
// release fields stay empty because no local container serves traffic.
func (r *CaddyRouter) InstallSteerRoute(orgID, appName, domain, upstream string) error {
	if domain == "" {
		return errors.New("domain required")
	}
	return r.steerRoute(orgID, appName, domain, upstream)
}

func (r *CaddyRouter) steerRoute(orgID, appName, domain, upstream string) error {
	if err := validateTenantSlugs(orgID, appName); err != nil {
		return err
	}
	if !validSteerAddr(upstream) {
		return errors.New("invalid steer upstream")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	key := tenantKey(orgID, appName)
	curr, exists := r.routes[key]
	if !exists {
		if domain == "" {
			return fmt.Errorf("%w for %s/%s", ErrNoRouteFound, orgID, appName)
		}
		next := RouteEntry{
			OrgID: orgID, AppName: appName, Domain: domain,
			SteerUpstream: upstream, UpdatedAt: time.Now().UTC(),
		}
		r.routes[key] = &next
		if err := r.applyTableLocked(); err != nil {
			delete(r.routes, key)
			return err
		}
		return nil
	}
	if curr.SteerUpstream == upstream {
		return nil
	}
	prev := *curr
	curr.SteerUpstream = upstream
	curr.UpdatedAt = time.Now().UTC()
	if err := r.applyTableLocked(); err != nil {
		*curr = prev
		return err
	}
	return nil
}

// validSteerAddr is the ADR-017 trust-edge check: a steer upstream is
// a CP-supplied URL the route table will proxy to, so it must be a
// plain http(s) URL — no userinfo, fragment, whitespace, or exotic
// schemes that could smuggle credentials or non-HTTP targets into the
// proxy config.
func validSteerAddr(s string) bool {
	if s == "" || len(s) > 300 || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.User != nil || u.Fragment != "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return u.Hostname() != ""
}

// steerAddrFor computes the address peers should proxy to reach this
// node's writer for an app (ADR-017): the node's advertised public edge
// (SMALLCLOUD_PUBLIC_HOST) when set — the promoted daemon's own Caddy
// holds the domain route — else the app's loopback upstream, correct
// only when the demoted node shares the host or LAN.
func (d *Daemon) steerAddrFor(upstream string) string {
	if h := strings.TrimSpace(os.Getenv("SMALLCLOUD_PUBLIC_HOST")); h != "" {
		if !strings.Contains(h, "://") {
			h = "https://" + h
		}
		return h
	}
	if upstream == "" {
		return ""
	}
	return "http://" + upstream
}

func (r *CaddyRouter) GetRoute(orgID, appName string) (RouteEntry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	curr, exists := r.routes[tenantKey(orgID, appName)]
	if !exists {
		return RouteEntry{}, false
	}
	return cloneRouteEntry(*curr), true
}

func (r *CaddyRouter) DeleteRoute(orgID, appName string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := tenantKey(orgID, appName)
	if _, exists := r.routes[key]; !exists {
		return false
	}
	delete(r.routes, key)
	// Re-render the table without this entry; otherwise the deleted app's
	// route stays live in Caddy until the next /load.
	r.reportApplyErr(r.applyTableLocked())
	return true
}

func (r *CaddyRouter) SnapshotRoutes() map[string]*RouteEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make(map[string]*RouteEntry, len(r.routes))
	for k, v := range r.routes {
		cp := cloneRouteEntry(*v)
		out[k] = &cp
	}
	return out
}

func (r *CaddyRouter) RestoreRoutes(routes map[string]*RouteEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.routes = make(map[string]*RouteEntry, len(routes))
	for k, v := range routes {
		if v == nil {
			continue
		}
		cp := cloneRouteEntry(*v)
		r.routes[k] = &cp
	}
}

// RenderRouteTable renders the complete managed route table as one Caddyfile —
// every /load replaces Caddy's whole config, so a per-entry POST wipes all
// other apps. Entries are sorted by domain for deterministic output.
func RenderRouteTable(entries []RouteEntry, healthPaths map[string]string) string {
	return renderRouteTable(entries, healthPaths, "", "")
}

func renderRouteTable(entries []RouteEntry, healthPaths map[string]string, accessLogDir, gateAddr string) string {
	sorted := make([]RouteEntry, len(entries))
	copy(sorted, entries)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Domain < sorted[j].Domain })
	var b strings.Builder
	for _, e := range sorted {
		b.WriteString(renderCaddyfile(e, healthPaths[tenantKey(e.OrgID, e.AppName)], accessLogDir, gateAddr))
	}
	return b.String()
}

func RenderCaddyfile(entry RouteEntry, healthPath string) string {
	return renderCaddyfile(entry, healthPath, "", "")
}

// writeAccessLog emits the per-site `log` directive sending JSON access
// records to <dir>/<domain>.access.log (EXP-G2). Per-site files keep Caddy
// writers from interleaving lines.
func writeAccessLog(b *strings.Builder, domain, dir string) {
	if dir == "" {
		return
	}
	b.WriteString("\tlog {\n\t\toutput file ")
	b.WriteString(dir)
	b.WriteByte('/')
	b.WriteString(domain)
	b.WriteString(".access.log\n\t\tformat json\n\t}\n")
}

// writeShareKeyLogSkip keeps ?key= share tokens out of access logs: the
// first gated request carries the raw token in the query string before the
// gate's 302 + cookie strips it. log_skip drops the whole record for
// key-bearing requests rather than writing the token to disk.
func writeShareKeyLogSkip(b *strings.Builder, private bool) {
	if !private {
		return
	}
	b.WriteString("\t@sharekey query key=*\n\tlog_skip @sharekey\n")
}

func renderCaddyfile(entry RouteEntry, healthPath, accessLogDir, gateAddr string) string {
	var b strings.Builder
	b.Grow(512)
	steered := entry.SteerUpstream != ""
	if entry.Halted && !steered {
		b.WriteString(entry.Domain)
		b.WriteString(" {\n")
		writeAccessLog(&b, entry.Domain, accessLogDir)
		writeShareKeyLogSkip(&b, entry.Private)
		b.WriteString("\theader Retry-After 3600\n\trespond \"402 Payment Required: SmallCloud monthly spend cap reached\" 402\n}\n")
		return b.String()
	}
	if healthPath == "" {
		healthPath = "/healthz"
	}
	b.WriteString(entry.Domain)
	b.WriteString(" {\n")
	writeAccessLog(&b, entry.Domain, accessLogDir)
	writeShareKeyLogSkip(&b, entry.Private)
	if entry.Private && gateAddr == "" {
		// No gate address means forward_auth can't be rendered — fail
		// closed rather than expose a private app publicly.
		b.WriteString("\trespond \"503 Service Unavailable: private app gate not configured\" 503\n}\n")
		return b.String()
	}
	if entry.Private {
		// End-user gate: Caddy forwards each request to the daemon's share-token
		// check first; 2xx falls through to reverse_proxy, 401 is served to the
		// client. A valid ?key= gets a 302 + cookie so share URLs stay clean.
		b.WriteString("\tforward_auth ")
		b.WriteString(gateAddr)
		b.WriteString(" {\n\t\turi /v1/gate/")
		b.WriteString(entry.OrgID)
		b.WriteByte('/')
		b.WriteString(entry.AppName)
		if strings.HasPrefix(gateAddr, "https://") {
			// Daemon serves TLS (SMALLCLOUD_TLS_CERT) — its cert is
			// self-signed, so the auth subrequest must skip verification.
			b.WriteString("\n\t\ttls_insecure_skip_verify")
		}
		b.WriteString("\n\t}\n")
	}
	b.WriteString("\tencode zstd gzip\n")
	if steered {
		// Edge replicas P3c (ADR-017): this node was demoted — proxy
		// every request to the promoted writer CP directed us at.
		// Budget halt doesn't apply: no local containers serve traffic.
		b.WriteString("\treverse_proxy ")
		b.WriteString(entry.SteerUpstream)
		b.WriteString(" {\n")
		if strings.HasPrefix(entry.SteerUpstream, "https://") {
			// HTTPS upstreams get their Host rewritten to the upstream
			// authority by the transport — the peer's edge routes on the
			// app domain, so pin Host (and SNI below) back to it.
			b.WriteString("\t\theader_up Host {http.request.host}\n")
			// App-edge certs are internal-CA today — the proxy can't
			// verify them. A public-CA deployment can drop this once
			// certs are real (ADR-017).
			b.WriteString("\t\ttransport http {\n\t\t\ttls_insecure_skip_verify\n")
			// The upstream is the promoted node's edge address (often an
			// IP:port) — without an explicit SNI Caddy sends the IP as the
			// TLS server name and the peer's cert lookup fails. The peer
			// serves this app's domain, so ask for that cert by name.
			b.WriteString("\t\t\ttls_server_name ")
			b.WriteString(entry.Domain)
			b.WriteString("\n\t\t}\n")
		}
		b.WriteString("\t\thealth_uri ")
		b.WriteString(healthPath)
		b.WriteString("\n\t\thealth_interval 5s\n\t\tlb_try_duration 2s\n\t}\n}\n")
		return b.String()
	}
	if entry.ReadUpstream != "" {
		// Edge read replicas P2: GET/HEAD go to the read-only replica,
		// everything else falls through to the primary route below.
		// The daemon only sets ReadUpstream while lag is within bound.
		b.WriteString("\t@reads method GET HEAD\n\treverse_proxy @reads ")
		b.WriteString(entry.ReadUpstream)
		b.WriteString(" {\n\t\thealth_uri ")
		b.WriteString(healthPath)
		b.WriteString("\n\t\thealth_interval 5s\n\t\tlb_try_duration 2s\n\t}\n")
	}
	b.WriteString("\treverse_proxy ")
	b.WriteString(entry.ActiveUpstream)
	if entry.CanaryWeight > 0 && entry.StandbyUpstream != "" {
		activeWeight := 100 - entry.CanaryWeight
		b.WriteByte(' ')
		b.WriteString(entry.StandbyUpstream)
		b.WriteString(" {\n\t\tlb_policy weighted_round_robin ")
		b.WriteString(strconv.Itoa(activeWeight))
		b.WriteByte(' ')
		b.WriteString(strconv.Itoa(entry.CanaryWeight))
		b.WriteString("\n\t\thealth_uri ")
		b.WriteString(healthPath)
		b.WriteString("\n\t\thealth_interval 5s\n\t\tlb_try_duration 2s\n\t}\n}\n")
		return b.String()
	}
	b.WriteString(" {\n\t\thealth_uri ")
	b.WriteString(healthPath)
	b.WriteString("\n\t\thealth_interval 5s\n\t\tlb_try_duration 2s\n\t}\n}\n")
	return b.String()
}
