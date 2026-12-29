package cp

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/creova-gif/smallcloud/pkg/githubapp"
)

const (
	maxTaskBody = 1 << 20
	// maxTunnelResponse bounds a relayed result body. Result.Body is
	// base64-inflated inside the JSON envelope (~4/3x), so this covers
	// the daemon's 8MiB response cap with headroom.
	maxTunnelResponse = 12 << 20
	defaultPollMs     = 25000
	defaultRelayMs    = 60000
	// relayLongMs covers routes whose daemon work is synchronous and
	// slow — docker builds, source promotion, container restarts. The
	// CP http.Server WriteTimeout must exceed it.
	relayLongMs = 15 * time.Minute
)

// readTaskBody reads a relayed request body. A bare
// io.LimitReader(r.Body, maxTaskBody) silently truncates at 1MiB while
// the daemon accepts much larger payloads (source uploads, webhook
// deliveries) — the daemon would then see a corrupt body. Overflow
// gets an explicit 413 instead.
func readTaskBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxTaskBody+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	if len(body) > maxTaskBody {
		writeErr(w, http.StatusRequestEntityTooLarge, "request body too large")
		return nil, false
	}
	return body, true
}

// relayTimeoutFor picks the relay deadline by route: reads and quick
// mutations keep the short window; deploys/uploads/app mutations under
// /v1/apps run synchronously on the daemon (docker build included) and
// legitimately exceed it. Query strings are stripped before matching.
func relayTimeoutFor(method, daemonPath string) time.Duration {
	if method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions {
		return time.Duration(defaultRelayMs) * time.Millisecond
	}
	base := strings.SplitN(daemonPath, "?", 2)[0]
	switch {
	case base == "/v1/deploy", base == "/v1/preview", base == "/v1/rollback",
		base == "/v1/canary", base == "/v1/canary/reconcile", base == "/v1/drill",
		base == "/v1/restore", base == "/v1/prune", base == "/v1/apps",
		strings.HasPrefix(base, "/v1/apps/"):
		return relayLongMs
	}
	return time.Duration(defaultRelayMs) * time.Millisecond
}

// Server is the control-plane HTTP surface.
type Server struct {
	store          *Store
	stripeSecret   string          // whsec_ endpoint secret for /v1/webhooks/stripe
	stripeCheckout *StripeCheckout // subscription-creation config
	hostedEnabled  bool            // §4.2 gate: hosted compute sells only behind compute isolation
	managed        *ManagedStorage // real object-storage backend for managed replica buckets
	// sharedBucketCreds lets linked (customer-controlled) daemons pull the
	// bucket-wide managed-storage credentials. Off by default: those creds
	// are scoped to the whole bucket, not the org prefix, so only
	// operator-run hosted daemons may receive them unless the operator
	// explicitly accepts the cross-tenant exposure.
	sharedBucketCreds bool

	// registerFails throttles unauthenticated daemon pairing attempts per
	// client IP — the pairing code is the only credential on that route.
	regMu      sync.Mutex
	regFails   map[string]*regAttempt
	regMaxFail int
	regLockFor time.Duration

	// webhookHits throttles the unauthenticated GitHub webhook ingress
	// per client IP — each admitted delivery occupies a tunnel task.
	whMu   sync.Mutex
	whHits map[string]int
	whWin  time.Time

	// exportTokens tracks in-flight CP-side org exports (ADR-015):
	// single-use upload capabilities minted per GET /v1/export and the
	// temp files their bundles land in. In-memory only — a CP restart
	// just fails the in-flight export, which the customer can retry.
	exportMu     sync.Mutex
	exportTokens map[string]*exportToken
	exportDir    string

	// GitHub App flow (EXP-F P2, cp/githubapp.go): API base, public
	// URL for manifest redirects, the CP's OAuth app credentials for
	// code conversion, plus per-org token minters and in-flight
	// manifest/install nonces.
	ghMu           sync.Mutex
	githubAPI      string
	githubPublic   string
	ghClientID     string
	ghClientSecret string
	githubHTTP     *http.Client
	minters        map[string]*githubapp.Minter
	pending        map[string]pendingFlow
}

type regAttempt struct {
	fails      int
	lockedTill time.Time
}

func NewServer(store *Store) *Server {
	return &Server{store: store, regFails: make(map[string]*regAttempt), regMaxFail: 10,
		regLockFor: time.Minute, exportTokens: make(map[string]*exportToken)}
}

// SetExportDir overrides where daemon-pushed export bundles are staged
// (default: $TMPDIR/smallcloud-exports). Bundles contain customer data —
// point this at encrypted/scratch storage in production.
func (s *Server) SetExportDir(dir string) { s.exportDir = dir }

// SetStripeSecret configures the Stripe webhook endpoint secret.
func (s *Server) SetStripeSecret(secret string) { s.stripeSecret = secret }

// SetHostedEnabled flips the CP-3 hosted-compute gate. Hard prerequisite
// per THREAT_MODEL §4.2: do not enable without compute isolation
// (rootless builds / microVM) — linked mode is unaffected.
func (s *Server) SetHostedEnabled(on bool) {
	s.hostedEnabled = on
	s.store.setHostedEnabled(on)
}

// SetManagedStorage configures the real object-storage backend behind
// managed replica buckets. Without it, /v1/daemons/bucket reports
// not-configured and daemons keep BYO replica URLs.
func (s *Server) SetManagedStorage(ms *ManagedStorage) { s.managed = ms }

// SetSharedBucketCreds acknowledges that managed-bucket credentials are
// bucket-wide and may be handed to linked (customer-controlled) daemons.
// Without it, /v1/daemons/bucket only serves hosted-compute orgs.
func (s *Server) SetSharedBucketCreds(on bool) { s.sharedBucketCreds = on }

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// Handler mounts the CP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		// A CP that can't persist state must not report healthy — billing
		// and placement writes would silently drop.
		if err := s.store.PersistErr(); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "degraded", "error": "state persist failing"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":        "ok",
			"role":          map[bool]string{true: "reader", false: "writer"}[s.store.IsReadOnly()],
			"state_version": s.store.StateVersion(),
		})
	})
	mux.HandleFunc("POST /v1/accounts", s.handleCreateAccount)
	mux.HandleFunc("POST /v1/orgs", s.handleCreateOrg)
	mux.HandleFunc("POST /v1/links", s.handleCreateLink)
	mux.HandleFunc("POST /v1/daemons/register", s.handleRegisterDaemon)
	mux.HandleFunc("GET /v1/daemons", s.handleListDaemons)
	mux.HandleFunc("DELETE /v1/daemons/{id}", s.handleDeleteDaemon)
	mux.HandleFunc("GET /v1/tunnel/poll", s.handleTunnelPoll)
	mux.HandleFunc("POST /v1/tunnel/respond", s.handleTunnelRespond)
	mux.HandleFunc("POST /v1/tunnel/export-upload", s.handleExportUpload)
	// Relay: any CP client request forwarded to a linked daemon over the
	// tunnel. Path is /v1/relay/{daemonID}/<daemon path>.
	mux.HandleFunc("/v1/relay/", s.handleRelay)
	// CP-1: human-facing deploy route (account-authed, org-resolved) and
	// the GitHub webhook ingress that relays verbatim to the bound daemon.
	mux.HandleFunc("POST /v1/deploy", s.handleDeploy)
	mux.HandleFunc("POST /v1/preview", s.handlePreviewDeploy)
	mux.HandleFunc("PUT /v1/apps/{org}/{app}/source", s.handleUploadSource)
	mux.HandleFunc("PUT /v1/apps/{org}/{app}/source/chunks/{upload}", s.handleSourceChunk)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/source/chunks/{upload}/complete", s.handleSourceChunk)
	mux.HandleFunc("DELETE /v1/apps/{org}/{app}/source/chunks/{upload}", s.handleSourceChunk)
	mux.HandleFunc("GET /v1/apps/{org}/{app}/status", s.handleAppStatus)
	mux.HandleFunc("GET /v1/apps/{org}/{app}/logs", s.handleAppLogs)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/rollback", s.handleAppRollback)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/canary", s.handleAppCanary)
	mux.HandleFunc("DELETE /v1/apps/{org}/{app}", s.handleAppDelete)
	mux.HandleFunc("PUT /v1/apps/{org}/{app}/visibility", s.handleAppVisibility)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/shares", s.handleAppShareMint)
	mux.HandleFunc("DELETE /v1/apps/{org}/{app}/shares", s.handleAppShareRevoke)
	mux.HandleFunc("GET /v1/apps/{org}/{app}/env", s.handleAppEnvKeys)
	mux.HandleFunc("PUT /v1/apps/{org}/{app}/env", s.handleAppEnvWrite)
	mux.HandleFunc("DELETE /v1/apps/{org}/{app}/env", s.handleAppEnvWrite)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/env/reveal", s.handleAppEnvReveal)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/budget", s.handleAppBudget)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/restore", s.handleAppRestore)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/promote", s.handleAppPromote)
	mux.HandleFunc("GET /v1/apps/{org}/{app}/failover", s.handleAppFailover)
	mux.HandleFunc("GET /v1/apps/{org}/{app}/previews", s.handleAppPreviewsList)
	mux.HandleFunc("POST /v1/apps/{org}/{app}/previews", s.handleAppPreviewCreate)
	mux.HandleFunc("DELETE /v1/apps/{org}/{app}/previews", s.handleAppPreviewDelete)
	mux.HandleFunc("GET /v1/tokens", s.handleTokensList)
	mux.HandleFunc("PUT /v1/tokens", s.handleTokenMint)
	mux.HandleFunc("DELETE /v1/tokens", s.handleTokenRevoke)
	mux.HandleFunc("GET /v1/events", s.handleEvents)
	mux.HandleFunc("GET /v1/apps", s.handleAppsList)
	mux.HandleFunc("GET /v1/metrics", s.handleMetrics)
	mux.HandleFunc("GET /v1/alerts", s.handleAlertsList)
	mux.HandleFunc("POST /v1/alerts", s.handleAlertPut)
	mux.HandleFunc("DELETE /v1/alerts", s.handleAlertDelete)
	mux.HandleFunc("GET /v1/alert-channels", s.handleAlertChannelGet)
	mux.HandleFunc("PUT /v1/alert-channels", s.handleAlertChannelPut)
	mux.HandleFunc("DELETE /v1/alert-channels", s.handleAlertChannelDelete)
	mux.HandleFunc("GET /v1/bindings", s.handleBindingsList)
	mux.HandleFunc("PUT /v1/bindings", s.handleBindingPut)
	mux.HandleFunc("DELETE /v1/bindings", s.handleBindingDelete)
	mux.HandleFunc("POST /v1/webhooks/github", s.handleGitHubWebhook)
	mux.HandleFunc("POST /v1/tunnel/events", s.handleTunnelEvents)
	// CP-2: Stripe webhook (own signature verify), subscription +
	// metering console surfaces, managed-bucket pull.
	mux.HandleFunc("POST /v1/webhooks/stripe", s.handleStripeWebhook)
	mux.HandleFunc("GET /v1/subscription", s.handleGetSubscription)
	mux.HandleFunc("GET /v1/metering", s.handleMetering)
	mux.HandleFunc("GET /v1/invoice", s.handleInvoice)
	mux.HandleFunc("GET /v1/export", s.handleExport)
	mux.HandleFunc("GET /v1/daemons/bucket", s.handleDaemonBucket)
	mux.HandleFunc("GET /v1/daemons/github-token", s.handleDaemonGitHubToken)
	// Edge replicas P3a (ADR-014): wants report + assignment poll.
	mux.HandleFunc("POST /v1/daemons/replica-wants", s.handleDaemonReplicaWants)
	mux.HandleFunc("GET /v1/daemons/replica-assignments", s.handleDaemonReplicaAssignments)
	// EXP-F P2: hosted GitHub App manifest → install → token vending.
	mux.HandleFunc("GET /v1/github-app/manifest", s.handleGitHubAppManifest)
	mux.HandleFunc("GET /v1/github-app/callback", s.handleGitHubAppCallback)
	mux.HandleFunc("GET /v1/github-app/callback/{state}", s.handleGitHubAppCallback)
	mux.HandleFunc("GET /v1/github-app/install", s.handleGitHubAppInstall)
	mux.HandleFunc("GET /v1/github-app/install/callback", s.handleGitHubAppInstallCallback)
	// CP-3: hosted worker provisioning + placement surface.
	mux.HandleFunc("POST /v1/orgs/{id}/worker-link", s.handleWorkerLink)
	mux.HandleFunc("GET /v1/placement", s.handlePlacement)
	// CP-4: console + its orgs feed.
	mux.HandleFunc("GET /console", s.handleConsole)
	mux.HandleFunc("GET /console/", s.handleConsole)
	// Marketing site (p-G-0): served by the CP itself at / — the nav
	// CTA and console login point at each other on the same origin.
	mux.HandleFunc("GET /{$}", s.handleSite)
	mux.HandleFunc("GET /{page}", s.handleSite)
	mux.HandleFunc("GET /assets/", s.handleSite)
	mux.HandleFunc("GET /v1/orgs", s.handleListOrgs)
	mux.HandleFunc("POST /v1/billing/checkout", s.handleBillingCheckout)
	if s.store.IsReadOnly() {
		// Read replica (docs/designs/cp-read-replicas.md): GETs serve
		// from the in-memory snapshot refreshed off the versioned
		// backend; every mutation is refused so operators route writes
		// and tunnel/webhook traffic to the writer at the LB.
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"control plane is a read replica — mutations require the writer","code":"CP_READ_ONLY"}` + "\n"))
				return
			}
			mux.ServeHTTP(w, r)
		})
	}
	return mux
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	// Account creation is unauthenticated — throttle per-IP like daemon
	// registration so the endpoint can't be used to flood the store.
	ip := registerClientIP(r)
	if s.registerLocked(ip) {
		writeErr(w, http.StatusTooManyRequests, "too many requests")
		return
	}
	s.registerFail(ip)
	var req struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxTaskBody)).Decode(&req); err != nil || strings.TrimSpace(req.Email) == "" {
		writeErr(w, http.StatusBadRequest, "email required")
		return
	}
	acct, token := s.store.CreateAccount(strings.TrimSpace(req.Email))
	writeJSON(w, http.StatusOK, map[string]any{
		"account": acct,
		"token":   token, // shown once — like daemon sc_* mints
	})
}

func (s *Server) handleCreateOrg(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	var req struct {
		Name    string `json:"name"`
		Compute string `json:"compute"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxTaskBody)).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		writeErr(w, http.StatusBadRequest, "name required")
		return
	}
	// AccountID comes from the credential — never the request body.
	org, err := s.store.CreateOrg(acct.ID, strings.TrimSpace(req.Name), req.Compute)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, org)
}

func (s *Server) handleCreateLink(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	var req struct {
		OrgID string `json:"org_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxTaskBody)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.store.OrgOwnedBy(acct.ID, req.OrgID) == nil {
		writeErr(w, http.StatusForbidden, "org not found for account")
		return
	}
	link, err := s.store.CreateLink(req.OrgID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, link)
}

func (s *Server) handleRegisterDaemon(w http.ResponseWriter, r *http.Request) {
	ip := registerClientIP(r)
	if s.registerLocked(ip) {
		writeErr(w, http.StatusTooManyRequests, "too many registration attempts")
		return
	}
	var req struct {
		Code  string `json:"code"`
		Label string `json:"label"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, maxTaskBody)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "code required")
		return
	}
	reg, err := s.store.RegisterDaemon(req.Code, req.Label)
	if err != nil {
		s.registerFail(ip)
		writeErr(w, http.StatusUnauthorized, err.Error())
		return
	}
	s.registerOK(ip)
	writeJSON(w, http.StatusOK, reg)
}

// registerClientIP keys throttling on the direct peer only — X-Forwarded-For
// is client-controlled and would let an attacker rotate identities.
func registerClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) registerLocked(ip string) bool {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	a := s.regFails[ip]
	return a != nil && time.Now().Before(a.lockedTill)
}

// webhookLimited reports whether ip exceeded the per-minute webhook
// ingress budget (120/min — generous for GitHub's delivery bursts,
// tight enough that a flood can't fill tunnel queues).
func (s *Server) webhookLimited(ip string) bool {
	s.whMu.Lock()
	defer s.whMu.Unlock()
	if s.whHits == nil {
		s.whHits = make(map[string]int)
	}
	now := time.Now()
	if now.Sub(s.whWin) >= time.Minute {
		s.whWin = now
		s.whHits = make(map[string]int)
	}
	if len(s.whHits) > 65536 { // bound memory under IP churn
		s.whHits = make(map[string]int)
	}
	s.whHits[ip]++
	return s.whHits[ip] > 120
}

func (s *Server) registerFail(ip string) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	if len(s.regFails) > 4096 {
		s.regFails = make(map[string]*regAttempt)
	}
	a := s.regFails[ip]
	if a == nil {
		a = &regAttempt{}
		s.regFails[ip] = a
	}
	a.fails++
	if a.fails >= s.regMaxFail {
		a.lockedTill = time.Now().Add(s.regLockFor)
		a.fails = 0
	}
}

func (s *Server) registerOK(ip string) {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	delete(s.regFails, ip)
}

func (s *Server) handleListDaemons(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	s.store.mu.Lock()
	out := make([]LinkedDaemon, 0, len(s.store.Daemons))
	for _, d := range s.store.Daemons {
		if org := s.store.Orgs[d.OrgID]; org.AccountID != acct.ID {
			continue
		}
		d.SecretSHA256 = ""
		d.RelaySecret = "" // never serialize live credentials
		out = append(out, d)
	}
	s.store.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"daemons": out})
}

// handleDeleteDaemon removes a daemon registration — its credential,
// relay secret, repo bindings, and queued tunnel work all stop working.
// A daemon may delete itself with its tunnel credential (cloud unlink);
// account holders may delete daemons in their orgs.
func (s *Server) handleDeleteDaemon(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if d, err := s.daemonAuth(r); err == nil {
		if d.ID != id {
			writeErr(w, http.StatusForbidden, "cannot delete another daemon")
			return
		}
		s.store.RemoveDaemon(id)
		s.store.CancelWaiters(id)
		writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
		return
	}
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	d := s.store.DaemonByID(id)
	if d == nil {
		writeErr(w, http.StatusNotFound, "daemon not found")
		return
	}
	if s.store.OrgOwnedBy(acct.ID, d.OrgID) == nil {
		writeErr(w, http.StatusForbidden, "daemon not owned by account")
		return
	}
	s.store.RemoveDaemon(id)
	s.store.CancelWaiters(id)
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

// daemonAuth authenticates tunnel-side requests: Authorization: Bearer
// <daemonID>:<secret>.
func (s *Server) daemonAuth(r *http.Request) (*LinkedDaemon, error) {
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	id, secret, ok := strings.Cut(auth, ":")
	if !ok || id == "" || secret == "" {
		return nil, ErrDaemonMissing
	}
	return s.store.Authenticate(id, secret)
}

func (s *Server) handleTunnelPoll(w http.ResponseWriter, r *http.Request) {
	d, err := s.daemonAuth(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	wait := time.Duration(defaultPollMs) * time.Millisecond
	if wms := r.URL.Query().Get("wait_ms"); wms != "" {
		var ms int
		if _, err := fmt.Sscanf(wms, "%d", &ms); err == nil && ms > 0 && ms <= 30000 {
			wait = time.Duration(ms) * time.Millisecond
		}
	}
	s.store.NoteSeen(d.ID)
	task := s.store.PollCtx(r.Context(), d.ID, wait)
	if task == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, task)
}

func (s *Server) handleTunnelRespond(w http.ResponseWriter, r *http.Request) {
	d, err := s.daemonAuth(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var res TunnelResult
	if err := json.NewDecoder(io.LimitReader(r.Body, maxTunnelResponse)).Decode(&res); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.store.Resolve(d.ID, res); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "delivered"})
}

// handleRelay forwards a CP-side request to a linked daemon over the
// tunnel and writes the daemon's response back.
func (s *Server) handleRelay(w http.ResponseWriter, r *http.Request) {
	// /v1/relay/{daemonID}/<daemon path>
	// Account-authed + org-scoped: without this, anyone who learns a
	// daemon ID could relay org-scoped requests through the tunnel.
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v1/relay/")
	daemonID, daemonPath, _ := strings.Cut(rest, "/")
	if daemonID == "" {
		writeErr(w, http.StatusBadRequest, "daemon id required")
		return
	}
	daemon := s.store.DaemonByID(daemonID)
	if daemon == nil {
		writeErr(w, http.StatusNotFound, "daemon not found")
		return
	}
	org := s.store.OrgOwnedBy(acct.ID, daemon.OrgID)
	if org == nil {
		writeErr(w, http.StatusForbidden, "daemon not owned by account")
		return
	}
	// Same hosted-compute gate as relayOrgRequest — the generic relay
	// must not become a back door around THREAT_MODEL §4.2 while
	// compute isolation is off.
	if org.Compute == "hosted" && !s.hostedEnabled {
		writeErr(w, http.StatusNotImplemented,
			"hosted compute requires compute isolation (THREAT_MODEL §4.2) — gate not lifted")
		return
	}
	// Same billing gate as relayOrgRequest, applied to every mutating
	// relay path — otherwise a canceled org could still deploy, upload
	// source, or mutate apps through the generic relay.
	if r.Method != http.MethodGet && r.Method != http.MethodHead &&
		r.Method != http.MethodOptions && s.store.SubscriptionBlocks(daemon.OrgID) {
		writeErr(w, http.StatusPaymentRequired, "org subscription is not active")
		return
	}
	daemonPath = "/" + daemonPath
	if q := r.URL.RawQuery; q != "" {
		daemonPath += "?" + q
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	headers := map[string]string{"Content-Type": r.Header.Get("Content-Type")}
	task := TunnelTask{ID: newID("task"), Method: r.Method, Path: daemonPath,
		Headers: headers, Body: body}
	// Always inject the CP-minted org-scoped relay token — the daemon
	// sees an ordinary scoped request. Never forward the caller's
	// Authorization: it's a CP-side credential (tunnel or account),
	// meaningless to the daemon.
	task.Headers["Authorization"] = "Bearer " + daemon.RelaySecret
	ch, err := s.store.Enqueue(daemonID, task)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	select {
	case res := <-ch:
		if res.Error != "" {
			writeErr(w, http.StatusBadGateway, res.Error)
			return
		}
		for k, v := range res.Headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(res.Status)
		_, _ = w.Write(res.Body)
	case <-time.After(relayTimeoutFor(r.Method, daemonPath)):
		s.store.CancelTask(task.ID)
		writeErr(w, http.StatusGatewayTimeout, ErrTaskTimeout.Error())
	case <-r.Context().Done():
		s.store.CancelTask(task.ID)
		return
	}
}

// accountAuth resolves Authorization: Bearer sc_acct_* to the account.
func (s *Server) accountAuth(r *http.Request) *Account {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" || !strings.HasPrefix(token, "sc_acct_") {
		return nil
	}
	return s.store.AuthenticateAccount(token)
}

// handleDeploy is the human-facing CP deploy: account-authed, resolved to
// the org's online linked daemon, then relayed verbatim over the tunnel.
// compute=hosted orgs return 501 until CP-3.
func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	// The deploy body nests org under config.app — same peek the daemon
	// uses for scope extraction.
	var peek struct {
		Config struct {
			App struct {
				OrgID string `json:"org_id"`
			} `json:"app"`
		} `json:"config"`
		OrgID string `json:"org_id"`
	}
	if err := json.Unmarshal(body, &peek); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid deploy body")
		return
	}
	orgName := peek.OrgID
	if orgName == "" {
		orgName = peek.Config.App.OrgID
	}
	s.relayOrgRequest(w, r, acct.ID, orgName, "POST", "/v1/deploy", body, "application/json")
}

// handlePreviewDeploy relays preview deploys the same way — the request
// carries org_id top-level in PreviewRequest.
func (s *Server) handlePreviewDeploy(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	var peek struct {
		OrgID string `json:"org_id"`
	}
	if err := json.Unmarshal(body, &peek); err != nil || peek.OrgID == "" {
		writeErr(w, http.StatusBadRequest, "invalid preview body")
		return
	}
	s.relayOrgRequest(w, r, acct.ID, peek.OrgID, "POST", "/v1/preview", body, "application/json")
}

// handleUploadSource relays a source tar to the org's linked daemon —
// the org/app path values resolve the same way the daemon expects.
func (s *Server) handleUploadSource(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	orgName := r.PathValue("org")
	appName := r.PathValue("app")
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	path := "/v1/apps/" + url.PathEscape(orgName) + "/" + url.PathEscape(appName) + "/source"
	if q := r.URL.RawQuery; q != "" {
		path += "?" + q
	}
	s.relayOrgRequest(w, r, acct.ID, orgName, "PUT", path, body, "application/x-tar")
}

// handleSourceChunk relays one step of a chunked source upload — PUT a
// <=512KiB chunk, POST .../complete?sha256=, or DELETE to abort. Each
// request stays under the relay task bound; the daemon enforces the
// bundle cap across the session. Query params (index, sha256) pass
// through untouched.
func (s *Server) handleSourceChunk(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	orgName := r.PathValue("org")
	appName := r.PathValue("app")
	uploadID := r.PathValue("upload")
	var body []byte
	contentType := ""
	if r.Method == http.MethodPut || r.Method == http.MethodPost {
		var ok bool
		body, ok = readTaskBody(w, r)
		if !ok {
			return
		}
		contentType = r.Header.Get("Content-Type")
		if contentType == "" {
			contentType = "application/octet-stream"
		}
	}
	suffix := "/source/chunks/" + url.PathEscape(uploadID)
	if r.Method == http.MethodPost {
		suffix += "/complete"
	}
	path := "/v1/apps/" + url.PathEscape(orgName) + "/" + url.PathEscape(appName) + suffix
	if q := r.URL.RawQuery; q != "" {
		path += "?" + q
	}
	s.relayOrgRequest(w, r, acct.ID, orgName, r.Method, path, body, contentType)
}

// handleEvents relays the org's audit events from its linked daemon:
// GET /v1/events?org_id=<id-or-name>&app=&type=&limit=. The daemon-side
// filter is the tenant slug, so the org ref is canonicalized to org.Name
// before the query is forwarded.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	orgParam := strings.TrimSpace(r.URL.Query().Get("org_id"))
	if orgParam == "" {
		writeErr(w, http.StatusBadRequest, "org_id required")
		return
	}
	org := s.store.OrgForAccount(acct.ID, orgParam)
	if org == nil {
		writeErr(w, http.StatusForbidden, "org not found for account")
		return
	}
	q := r.URL.Query()
	q.Set("org_id", org.Name)
	s.relayOrgRequest(w, r, acct.ID, org.Name, "GET", "/v1/events?"+q.Encode(), nil, "")
}

// handleAppsList relays the daemon's app list (AppStatus incl. per-app
// budget state) for the org. The relay token's OrgScope makes the
// daemon filter to this tenant — no org_id param reaches the daemon.
func (s *Server) handleAppsList(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	orgParam := strings.TrimSpace(r.URL.Query().Get("org_id"))
	if orgParam == "" {
		writeErr(w, http.StatusBadRequest, "org_id required")
		return
	}
	org := s.appOrg(w, acct, orgParam)
	if org == nil {
		return
	}
	s.relayOrgRequest(w, r, acct.ID, org.Name, "GET", "/v1/apps", nil, "")
}

// appOrg resolves the {org} path value (id- or name-form) for app-scoped
// relays; writes the error response and returns nil on failure.
func (s *Server) appOrg(w http.ResponseWriter, acct *Account, orgParam string) *Org {
	org := s.store.OrgForAccount(acct.ID, orgParam)
	if org == nil {
		writeErr(w, http.StatusForbidden, "org not found for account")
		return nil
	}
	return org
}

// appAuth is the shared account-auth prelude for app-scoped relays.
func (s *Server) appAuth(w http.ResponseWriter, r *http.Request) *Account {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
	}
	return acct
}

func (s *Server) handleAppStatus(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	org := s.appOrg(w, acct, r.PathValue("org"))
	if org == nil {
		return
	}
	path := "/v1/status?org_id=" + url.QueryEscape(org.Name) + "&app_name=" + url.QueryEscape(r.PathValue("app"))
	s.relayOrgRequest(w, r, acct.ID, org.Name, "GET", path, nil, "")
}

func (s *Server) handleAppLogs(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	org := s.appOrg(w, acct, r.PathValue("org"))
	if org == nil {
		return
	}
	q := r.URL.Query()
	path := "/v1/logs?org_id=" + url.QueryEscape(org.Name) + "&app=" + url.QueryEscape(r.PathValue("app"))
	for _, k := range []string{"tail", "release_id"} {
		if v := q.Get(k); v != "" {
			path += "&" + k + "=" + url.QueryEscape(v)
		}
	}
	s.relayOrgRequest(w, r, acct.ID, org.Name, "GET", path, nil, "")
}

func (s *Server) handleAppRollback(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	org := s.appOrg(w, acct, r.PathValue("org"))
	if org == nil {
		return
	}
	body, _ := json.Marshal(map[string]string{
		"org_id":   org.Name,
		"app_name": r.PathValue("app"),
	})
	s.relayOrgRequest(w, r, acct.ID, org.Name, "POST", "/v1/rollback", body, "application/json")
}

func (s *Server) handleAppCanary(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	org := s.appOrg(w, acct, r.PathValue("org"))
	if org == nil {
		return
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	var req struct {
		CanaryWeight int `json:"canary_weight"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid canary body")
			return
		}
	}
	out, _ := json.Marshal(map[string]any{
		"org_id":        org.Name,
		"app_name":      r.PathValue("app"),
		"canary_weight": req.CanaryWeight,
	})
	s.relayOrgRequest(w, r, acct.ID, org.Name, "POST", "/v1/canary", out, "application/json")
}

func (s *Server) handleAppDelete(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	org := s.appOrg(w, acct, r.PathValue("org"))
	if org == nil {
		return
	}
	path := "/v1/apps?org_id=" + url.QueryEscape(org.Name) + "&app=" + url.QueryEscape(r.PathValue("app"))
	s.relayOrgRequest(w, r, acct.ID, org.Name, "DELETE", path, nil, "")
}

// handleAppVisibility relays the visibility flip verbatim — the daemon
// route is path-scoped, so org id/name canonicalization happens inside
// relayOrgRequest's path-segment rewrite.
func (s *Server) handleAppVisibility(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	orgParam := r.PathValue("org")
	if s.appOrg(w, acct, orgParam) == nil {
		return
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	path := "/v1/apps/" + url.PathEscape(orgParam) + "/" + url.PathEscape(r.PathValue("app")) + "/visibility"
	s.relayOrgRequest(w, r, acct.ID, orgParam, "PUT", path, body, "application/json")
}

func (s *Server) handleAppShareMint(w http.ResponseWriter, r *http.Request) {
	s.relayAppShare(w, r, "POST")
}

func (s *Server) handleAppShareRevoke(w http.ResponseWriter, r *http.Request) {
	s.relayAppShare(w, r, "DELETE")
}

func (s *Server) relayAppShare(w http.ResponseWriter, r *http.Request, method string) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	orgParam := r.PathValue("org")
	if s.appOrg(w, acct, orgParam) == nil {
		return
	}
	var body []byte
	if method != "GET" {
		var ok bool
		body, ok = readTaskBody(w, r)
		if !ok {
			return
		}
	}
	path := "/v1/apps/" + url.PathEscape(orgParam) + "/" + url.PathEscape(r.PathValue("app")) + "/shares"
	s.relayOrgRequest(w, r, acct.ID, orgParam, method, path, body, "application/json")
}

// handleAppRestore relays a snapshot-restore request — the daemon stops
// the app's containers, rolls the SQLite file back to the latest verified
// replica, and restarts. Audited daemon-side as snapshot_restored.
func (s *Server) handleAppRestore(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	orgParam := r.PathValue("org")
	if s.appOrg(w, acct, orgParam) == nil {
		return
	}
	path := "/v1/apps/" + url.PathEscape(orgParam) + "/" + url.PathEscape(r.PathValue("app")) + "/restore"
	s.relayOrgRequest(w, r, acct.ID, orgParam, "POST", path, nil, "application/json")
}

// --- previews -------------------------------------------------------------
// Ephemeral per-PR/per-experiment apps. The daemon owns TTL expiry, budget
// share caps, and the <slug>.preview.<domain> route; the CP only scopes
// org access and synthesizes canonical daemon bodies.

func (s *Server) handleAppPreviewsList(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	orgParam := r.PathValue("org")
	org := s.appOrg(w, acct, orgParam)
	if org == nil {
		return
	}
	path := "/v1/previews?org_id=" + url.QueryEscape(org.Name) + "&app_name=" + url.QueryEscape(r.PathValue("app"))
	s.relayOrgRequest(w, r, acct.ID, org.Name, "GET", path, nil, "")
}

func (s *Server) handleAppPreviewCreate(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	orgParam := r.PathValue("org")
	org := s.appOrg(w, acct, orgParam)
	if org == nil {
		return
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	var req map[string]any
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
	} else {
		req = map[string]any{}
	}
	req["org_id"] = org.Name
	req["app_name"] = r.PathValue("app")
	out, _ := json.Marshal(req)
	s.relayOrgRequest(w, r, acct.ID, org.Name, "POST", "/v1/preview", out, "application/json")
}

func (s *Server) handleAppPreviewDelete(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	orgParam := r.PathValue("org")
	org := s.appOrg(w, acct, orgParam)
	if org == nil {
		return
	}
	previewID := strings.TrimSpace(r.URL.Query().Get("preview_id"))
	if previewID == "" {
		writeErr(w, http.StatusBadRequest, "preview_id required")
		return
	}
	path := "/v1/preview?org_id=" + url.QueryEscape(org.Name) + "&app_name=" + url.QueryEscape(r.PathValue("app")) +
		"&preview_id=" + url.QueryEscape(previewID)
	s.relayOrgRequest(w, r, acct.ID, org.Name, "DELETE", path, nil, "")
}

// handleAppEnvKeys relays the env-var *names* listing — the daemon never
// returns values, so this is safe to expose through the console.
func (s *Server) handleAppEnvKeys(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	orgParam := r.PathValue("org")
	if s.appOrg(w, acct, orgParam) == nil {
		return
	}
	path := "/v1/apps/" + url.PathEscape(orgParam) + "/" + url.PathEscape(r.PathValue("app")) + "/env"
	s.relayOrgRequest(w, r, acct.ID, orgParam, "GET", path, nil, "")
}

// handleAppEnvWrite relays managed-secret writes (PUT merge / DELETE
// unset) verbatim — the daemon audits key names only, never values.
func (s *Server) handleAppEnvWrite(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	orgParam := r.PathValue("org")
	if s.appOrg(w, acct, orgParam) == nil {
		return
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	path := "/v1/apps/" + url.PathEscape(orgParam) + "/" + url.PathEscape(r.PathValue("app")) + "/env"
	s.relayOrgRequest(w, r, acct.ID, orgParam, r.Method, path, body, "application/json")
}

// handleAppEnvReveal relays the audited secret-reveal call — values cross
// the tunnel to the org's authenticated caller only.
func (s *Server) handleAppEnvReveal(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	orgParam := r.PathValue("org")
	if s.appOrg(w, acct, orgParam) == nil {
		return
	}
	path := "/v1/apps/" + url.PathEscape(orgParam) + "/" + url.PathEscape(r.PathValue("app")) + "/env/reveal"
	s.relayOrgRequest(w, r, acct.ID, orgParam, "POST", path, nil, "application/json")
}

// handleAppBudget relays a per-app monthly cap set to the daemon's meter
// endpoint. Only max_monthly_usd is forwarded — delta_usd stays a
// daemon-local manual adjustment.
func (s *Server) handleAppBudget(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	org := s.appOrg(w, acct, r.PathValue("org"))
	if org == nil {
		return
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	var req struct {
		MaxMonthlyUSD float64 `json:"max_monthly_usd"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.MaxMonthlyUSD <= 0 {
		writeErr(w, http.StatusBadRequest, "max_monthly_usd must be a positive number")
		return
	}
	out, _ := json.Marshal(map[string]any{
		"org_id":          org.Name,
		"app_name":        r.PathValue("app"),
		"max_monthly_usd": req.MaxMonthlyUSD,
	})
	s.relayOrgRequest(w, r, acct.ID, org.Name, "POST", "/v1/meter", out, "application/json")
}

// handleMetrics relays the daemon's Prometheus exposition verbatim.
// Per-app series carry org_id/app labels; the daemon's org_id filter
// keeps foreign tenants' series off shared daemons.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	orgParam := r.URL.Query().Get("org_id")
	if orgParam == "" {
		writeErr(w, http.StatusBadRequest, "org_id required")
		return
	}
	org := s.appOrg(w, acct, orgParam)
	if org == nil {
		return
	}
	s.relayOrgRequest(w, r, acct.ID, org.Name, "GET",
		"/metrics?org_id="+org.Name, nil, "")
}

// --- alert rules (Paper 14b) --------------------------------------------
// Org-scoped CRUD relayed to the daemon's /v1/alerts; org_id is
// canonicalized to the tenant slug like every other org surface.

func (s *Server) handleAlertsList(w http.ResponseWriter, r *http.Request) {
	acct, org := s.tokenOrg(w, r)
	if org == nil {
		return
	}
	s.relayOrgRequest(w, r, acct.ID, org.Name, "GET",
		"/v1/alerts?org_id="+org.Name, nil, "")
}

func (s *Server) handleAlertPut(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	var rule map[string]any
	if err := json.Unmarshal(body, &rule); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	orgParam, _ := rule["org_id"].(string)
	orgParam = strings.TrimSpace(orgParam)
	if orgParam == "" {
		writeErr(w, http.StatusBadRequest, "org_id required")
		return
	}
	org := s.appOrg(w, acct, orgParam)
	if org == nil {
		return
	}
	rule["org_id"] = org.Name
	out, _ := json.Marshal(rule)
	s.relayOrgRequest(w, r, acct.ID, org.Name, "POST", "/v1/alerts", out, "application/json")
}

func (s *Server) handleAlertDelete(w http.ResponseWriter, r *http.Request) {
	acct, org := s.tokenOrg(w, r)
	if org == nil {
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "id required")
		return
	}
	s.relayOrgRequest(w, r, acct.ID, org.Name, "DELETE",
		"/v1/alerts?org_id="+org.Name+"&id="+url.QueryEscape(id), nil, "")
}

// --- alert notification channels ------------------------------------------
// One webhook endpoint per org; the daemon signs alert_fired/resolved
// payloads with the channel secret (write-only — GET never returns it).

func (s *Server) handleAlertChannelGet(w http.ResponseWriter, r *http.Request) {
	acct, org := s.tokenOrg(w, r)
	if org == nil {
		return
	}
	s.relayOrgRequest(w, r, acct.ID, org.Name, "GET",
		"/v1/alert-channels?org_id="+org.Name, nil, "")
}

func (s *Server) handleAlertChannelPut(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	var ch map[string]any
	if err := json.Unmarshal(body, &ch); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	orgParam, _ := ch["org_id"].(string)
	orgParam = strings.TrimSpace(orgParam)
	if orgParam == "" {
		writeErr(w, http.StatusBadRequest, "org_id required")
		return
	}
	org := s.appOrg(w, acct, orgParam)
	if org == nil {
		return
	}
	ch["org_id"] = org.Name
	out, _ := json.Marshal(ch)
	s.relayOrgRequest(w, r, acct.ID, org.Name, "PUT", "/v1/alert-channels", out, "application/json")
}

func (s *Server) handleAlertChannelDelete(w http.ResponseWriter, r *http.Request) {
	acct, org := s.tokenOrg(w, r)
	if org == nil {
		return
	}
	s.relayOrgRequest(w, r, acct.ID, org.Name, "DELETE",
		"/v1/alert-channels?org_id="+org.Name, nil, "")
}

// --- git bindings (GitOps) ------------------------------------------------
// Repo→app bindings live on the daemon; the CP scopes every call to the
// caller's org so a customer can only bind/unbind their own repositories.
// The GitHub webhook ingress (POST /v1/webhooks/github) resolves bindings
// daemon-side on push.

func (s *Server) handleBindingsList(w http.ResponseWriter, r *http.Request) {
	acct, org := s.tokenOrg(w, r)
	if org == nil {
		return
	}
	s.relayOrgRequest(w, r, acct.ID, org.Name, "GET",
		"/v1/bindings?org_id="+org.Name, nil, "")
}

func (s *Server) handleBindingPut(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	var binding map[string]any
	if err := json.Unmarshal(body, &binding); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	orgParam, _ := binding["org_id"].(string)
	orgParam = strings.TrimSpace(orgParam)
	if orgParam == "" {
		writeErr(w, http.StatusBadRequest, "org_id required")
		return
	}
	org := s.appOrg(w, acct, orgParam)
	if org == nil {
		return
	}
	binding["org_id"] = org.Name
	out, _ := json.Marshal(binding)
	s.relayOrgRequest(w, r, acct.ID, org.Name, "PUT", "/v1/bindings", out, "application/json")
}

func (s *Server) handleBindingDelete(w http.ResponseWriter, r *http.Request) {
	acct, org := s.tokenOrg(w, r)
	if org == nil {
		return
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	if repo == "" {
		writeErr(w, http.StatusBadRequest, "repo required")
		return
	}
	// org_id proves ownership daemon-side: RemoveBindingForOrg 404s
	// bindings belonging to another tenant on a shared daemon.
	s.relayOrgRequest(w, r, acct.ID, org.Name, "DELETE",
		"/v1/bindings?repo="+url.QueryEscape(repo)+"&org_id="+org.Name, nil, "")
}

// --- scoped API tokens (Settings & Secrets) -----------------------------
//
// Tokens are daemon-global records with an org_scope; the CP scopes every
// call to the caller's org so a customer can only ever see or mint tokens
// for their own org — never the daemon's "*" admin credential.

func (s *Server) tokenOrg(w http.ResponseWriter, r *http.Request) (*Account, *Org) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return nil, nil
	}
	orgParam := r.URL.Query().Get("org_id")
	if orgParam == "" {
		writeErr(w, http.StatusBadRequest, "org_id required")
		return nil, nil
	}
	return acct, s.appOrg(w, acct, orgParam)
}

func (s *Server) handleTokensList(w http.ResponseWriter, r *http.Request) {
	acct, org := s.tokenOrg(w, r)
	if org == nil {
		return
	}
	// org_id rides alongside org_scope: the daemon's scope extractor reads
	// org_id for authorization while org_scope drives handler filtering.
	s.relayOrgRequest(w, r, acct.ID, org.Name, "GET",
		"/v1/tokens?org_id="+url.QueryEscape(org.Name)+"&org_scope="+url.QueryEscape(org.Name), nil, "")
}

func (s *Server) handleTokenMint(w http.ResponseWriter, r *http.Request) {
	acct := s.appAuth(w, r)
	if acct == nil {
		return
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	var req map[string]any
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid token body")
			return
		}
	}
	if req == nil {
		req = map[string]any{}
	}
	orgParam, _ := req["org_id"].(string)
	if q := r.URL.Query().Get("org_id"); orgParam == "" {
		orgParam = q
	}
	if orgParam == "" {
		writeErr(w, http.StatusBadRequest, "org_id required")
		return
	}
	org := s.appOrg(w, acct, orgParam)
	if org == nil {
		return
	}
	// Scope is always forced to the resolved org — customers cannot mint
	// "*" admin tokens through the control plane. org_id lets the daemon's
	// scope extractor authorize the org-scoped relay caller.
	delete(req, "org_id")
	req["org_id"] = org.Name
	req["org_scope"] = org.Name
	out, _ := json.Marshal(req)
	s.relayOrgRequest(w, r, acct.ID, org.Name, "PUT", "/v1/tokens", out, "application/json")
}

func (s *Server) handleTokenRevoke(w http.ResponseWriter, r *http.Request) {
	acct, org := s.tokenOrg(w, r)
	if org == nil {
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		writeErr(w, http.StatusBadRequest, "id required")
		return
	}
	path := "/v1/tokens?id=" + url.QueryEscape(id) +
		"&org_id=" + url.QueryEscape(org.Name) +
		"&org_scope=" + url.QueryEscape(org.Name)
	s.relayOrgRequest(w, r, acct.ID, org.Name, "DELETE", path, nil, "")
}

// canonicalizeOrgRef rewrites an id-form org reference to the canonical
// tenant slug (org.Name) inside a JSON relay body: top-level org_id plus
// config.app.org_id. Non-JSON bodies and non-matching refs pass through.
func canonicalizeOrgRef(body []byte, from, to string) []byte {
	if from == to || len(body) == 0 {
		return body
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}
	changed := false
	if v, ok := m["org_id"].(string); ok && v == from {
		m["org_id"] = to
		changed = true
	}
	if cfg, ok := m["config"].(map[string]any); ok {
		if app, ok := cfg["app"].(map[string]any); ok {
			if v, ok := app["org_id"].(string); ok && v == from {
				app["org_id"] = to
				changed = true
			}
		}
	}
	if !changed {
		return body
	}
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// relayOrgRequest resolves org→online daemon and relays the request,
// injecting the CP-minted org-scoped relay token. The daemon-side tenant
// slug is always org.Name (the relay token's OrgScope), so id-form org
// references in the path segment and JSON body are canonicalized first.
func (s *Server) relayOrgRequest(w http.ResponseWriter, r *http.Request,
	accountID, orgName, method, daemonPath string, body []byte, contentType string) {
	org := s.store.OrgForAccount(accountID, orgName)
	if org == nil {
		writeErr(w, http.StatusForbidden, "org not found for account")
		return
	}
	if org.Compute == "hosted" && !s.hostedEnabled {
		writeErr(w, http.StatusNotImplemented,
			"hosted compute requires compute isolation (THREAT_MODEL §4.2) — gate not lifted")
		return
	}
	// Billing gate covers every mutating relay, not just deploy/preview —
	// source uploads and app mutations are equally "deploying" for a
	// canceled org.
	if method != http.MethodGet && method != http.MethodHead &&
		s.store.SubscriptionBlocks(org.ID) {
		writeErr(w, http.StatusPaymentRequired, "org subscription is not active")
		return
	}
	if orgName != org.Name {
		daemonPath = strings.Replace(daemonPath, "/"+orgName+"/", "/"+org.Name+"/", 1)
		body = canonicalizeOrgRef(body, orgName, org.Name)
	}
	daemon := s.store.OnlineDaemonForOrg(org.ID)
	if daemon == nil {
		writeErr(w, http.StatusServiceUnavailable, "no online daemon linked to org")
		return
	}
	task := TunnelTask{ID: newID("task"), Method: method, Path: daemonPath,
		Headers: map[string]string{
			"Content-Type":  contentType,
			"Authorization": "Bearer " + daemon.RelaySecret,
		}, Body: body}
	ch, err := s.store.Enqueue(daemon.ID, task)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	select {
	case res := <-ch:
		for k, v := range res.Headers {
			w.Header().Set(k, v)
		}
		if res.Status == http.StatusOK && daemonPath == "/v1/deploy" {
			var peek struct {
				ReleaseID string `json:"release_id"`
				Config    struct {
					App struct {
						Name string `json:"name"`
					} `json:"app"`
				} `json:"config"`
			}
			if json.Unmarshal(body, &peek) == nil && peek.Config.App.Name != "" {
				s.store.RecordPlacement(Placement{
					OrgID: org.ID, AppName: peek.Config.App.Name,
					DaemonID: daemon.ID, Role: daemon.Role, ReleaseID: peek.ReleaseID,
				})
			}
		}
		w.WriteHeader(res.Status)
		_, _ = w.Write(res.Body)
	case <-time.After(relayTimeoutFor(method, daemonPath)):
		s.store.CancelTask(task.ID)
		writeErr(w, http.StatusGatewayTimeout, ErrTaskTimeout.Error())
	case <-r.Context().Done():
		s.store.CancelTask(task.ID)
	}
}

// handleWorkerLink mints a pairing code for provisioning a hosted worker
// daemon — the operator-side launcher feeds it to `smallcloud cloud link`
// on the worker instance (same daemon binary, compute=hosted).
func (s *Server) handleWorkerLink(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	orgID := r.PathValue("id")
	if s.store.OrgOwnedBy(acct.ID, orgID) == nil {
		writeErr(w, http.StatusForbidden, "org not found for account")
		return
	}
	org := s.store.OrgByID(orgID)
	if org == nil || org.Compute != "hosted" {
		writeErr(w, http.StatusBadRequest, "org is not compute=hosted")
		return
	}
	link, err := s.store.CreateLink(orgID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, link)
}

// handlePlacement reports where an app was last deployed (CP-3).
func (s *Server) handlePlacement(w http.ResponseWriter, r *http.Request) {
	acct := s.accountAuth(r)
	if acct == nil {
		writeErr(w, http.StatusUnauthorized, "account token required")
		return
	}
	org := s.store.OrgForAccount(acct.ID, r.URL.Query().Get("org_id"))
	if org == nil {
		writeErr(w, http.StatusForbidden, "org not found for account")
		return
	}
	appName := r.URL.Query().Get("app_name")
	if appName == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"placements": s.store.PlacementsForOrg(org.ID),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"placement": s.store.PlacementFor(org.ID, appName),
	})
}

// handleGitHubWebhook relays a raw GitHub delivery to a daemon that
// claims the repo — verbatim body + signature headers so the daemon's
// own HMAC check stays end-to-end. Repo names are self-asserted, so
// every claimant is tried in claim order until one accepts the
// signature (non-401/403); squatter claims can delay but not steal a
// repo's webhooks. Per-IP throttled: the route is unauthenticated and
// each admitted delivery occupies a tunnel task slot.
func (s *Server) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	if s.webhookLimited(registerClientIP(r)) {
		writeErr(w, http.StatusTooManyRequests, "too many requests")
		return
	}
	body, ok := readTaskBody(w, r)
	if !ok {
		return
	}
	// Installation-lifecycle events feed the hosted GitHub App registry
	// (EXP-F P2) before repo routing — they carry app_id, not a
	// repository binding, so they would otherwise fall through to
	// unbound_repo.
	if s.applyGitHubAppEvent(r.Header.Get("X-GitHub-Event"), body) {
		writeJSON(w, http.StatusAccepted, map[string]string{"outcome": "registry_updated"})
		return
	}
	var peek struct {
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
	}
	_ = json.Unmarshal(body, &peek)
	candidates := s.store.DaemonCandidatesForRepo(peek.Repository.FullName)
	if len(candidates) == 0 {
		writeJSON(w, http.StatusAccepted, map[string]string{"outcome": "unbound_repo"})
		return
	}
	for _, daemon := range candidates {
		// A push triggers deployFromPush on the daemon with no
		// subscription check of its own — gate here and ack (non-2xx
		// would make GitHub retry a delivery that can never succeed
		// until billing recovers). Same hosted-compute gate as
		// relayOrgRequest/handleRelay (THREAT_MODEL §4.2).
		if org := s.store.OrgByID(daemon.OrgID); org != nil {
			if org.Compute == "hosted" && !s.hostedEnabled {
				continue
			}
			if s.store.SubscriptionBlocks(daemon.OrgID) {
				writeJSON(w, http.StatusAccepted, map[string]string{"outcome": "subscription_inactive"})
				return
			}
		}
		task := TunnelTask{ID: newID("task"), Method: "POST", Path: "/webhooks/github",
			Headers: map[string]string{
				"Content-Type":        r.Header.Get("Content-Type"),
				"X-Hub-Signature-256": r.Header.Get("X-Hub-Signature-256"),
				"X-GitHub-Event":      r.Header.Get("X-GitHub-Event"),
				"X-GitHub-Delivery":   r.Header.Get("X-GitHub-Delivery"),
			}, Body: body}
		ch, err := s.store.Enqueue(daemon.ID, task)
		if err != nil {
			continue // queue full for this daemon — try the next claimant
		}
		select {
		case res := <-ch:
			if res.Status >= 200 && res.Status < 300 {
				// A 2xx means this claimant verified the delivery's
				// HMAC — proof of webhook-secret possession. Verified
				// claimants then exclusively get this repo's payloads.
				s.store.MarkRepoVerified(peek.Repository.FullName, daemon.ID)
				for k, v := range res.Headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(res.Status)
				_, _ = w.Write(res.Body)
				return
			}
			// Any non-2xx — signature rejected (401/403), daemon error
			// (5xx, e.g. no webhook secret configured), or unexpected —
			// means this claimant did not accept the delivery. Keep
			// trying claimants: repo claims are self-asserted, so a
			// squatter must not be able to end the relay for the real
			// owner by erroring.
			continue
		case <-time.After(relayTimeoutFor("POST", "/webhooks/github")):
			s.store.CancelTask(task.ID)
		case <-r.Context().Done():
			s.store.CancelTask(task.ID)
			return
		}
	}
	// Every claimant rejected the delivery. Do not echo the last
	// claimant's status/body/headers back to GitHub — those bytes are
	// claimant-controlled and could carry a squatter's chosen response.
	// Return a generic gateway failure so GitHub retries.
	writeErr(w, http.StatusBadGateway, "no claimant accepted the delivery")
}

// handleTunnelEvents ingests daemon→CP events (binding reports drive the
// webhook relay's repo index).
// validMeteringKey bounds daemon-supplied metering keys (app/month):
// non-empty, <=128 bytes, slug-safe charset — they become ledger keys
// persisted on every mutation.
func validMeteringKey(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

func (s *Server) handleTunnelEvents(w http.ResponseWriter, r *http.Request) {
	d, err := s.daemonAuth(r)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var ev struct {
		Kind   string            `json:"kind"`
		Repo   string            `json:"repo,omitempty"`
		Action string            `json:"action,omitempty"`
		Repos  []string          `json:"repos,omitempty"`
		Proofs map[string]string `json:"proofs,omitempty"`
		Extra  map[string]string `json:"extra,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&ev); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	switch ev.Kind {
	case "binding":
		if err := s.store.TrackBinding(d.ID, ev.Repo, ev.Action, ev.Extra["proof"]); err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
	case "bindings_snapshot":
		claims := make([]RepoClaim, 0, len(ev.Repos))
		for _, repo := range ev.Repos {
			claims = append(claims, RepoClaim{Repo: repo, Proof: ev.Proofs[repo]})
		}
		s.store.ReplaceBindingsFor(d.ID, claims)
	case "metering":
		// app/month are daemon-controlled strings — bound them before they
		// become metering keys, or a registered daemon grows the ledger
		// (and every persistLocked rewrite) without limit.
		app, month := ev.Extra["app"], ev.Extra["month"]
		if !validMeteringKey(app) || (month != "" && !validMeteringKey(month)) {
			writeErr(w, http.StatusBadRequest, "invalid metering app/month")
			return
		}
		// Cumulative reports upsert (self-healing on drops); a legacy
		// delta-only report still appends. ParseFloat accepts "+Inf" —
		// a non-finite total would poison every later JSON persist.
		if total, err := strconv.ParseFloat(ev.Extra["total_usd"], 64); err == nil && total > 0 && !math.IsInf(total, 0) && !math.IsNaN(total) {
			s.store.SetMeteredTotal(d.OrgID, app, month, total)
		} else if usd, _ := strconv.ParseFloat(ev.Extra["delta_usd"], 64); usd > 0 && !math.IsInf(usd, 0) && !math.IsNaN(usd) {
			s.store.RecordMetering(d.OrgID, app, month, usd)
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
