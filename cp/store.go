// Package cp is the smallcloud control plane (hosted tier): accounts,
// orgs, daemon links, and the tunnel that relays requests to linked
// BYO daemons (hosted-control-plane.md).
package cp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	ErrPairingExpired = errors.New("pairing code expired or unknown")
	ErrDaemonMissing  = errors.New("daemon not registered")
	ErrNoTunnelTask   = errors.New("no pending task")
	ErrTaskTimeout    = errors.New("daemon did not respond in time")
)

// Account is a human identity on the control plane.
type Account struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	TokenSHA256 string `json:"token_sha256"` // sc_acct_* — shown once at creation
	CreatedAt   string `json:"created_at"`
}

// Org groups apps + daemons under billing ownership.
type Org struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	AccountID string `json:"account_id"`
	Compute   string `json:"compute"` // "linked" | "hosted"
	CreatedAt string `json:"created_at"`
}

// Link is a one-time pairing code a daemon exchanges for a credential.
type Link struct {
	Code      string `json:"code"`
	OrgID     string `json:"org_id"`
	ExpiresAt string `json:"expires_at"`
}

// LinkedDaemon is a registered BYO daemon.
type LinkedDaemon struct {
	ID           string `json:"id"`
	OrgID        string `json:"org_id"`
	Role         string `json:"role"` // "byo" (user's daemon) | "worker" (CP-launched, hosted orgs)
	Region       string `json:"region,omitempty"`
	SecretSHA256 string `json:"secret_sha256"`
	RelaySecret  string `json:"relay_secret"` // sc_cp_* token CP presents on relayed tasks
	Label        string `json:"label,omitempty"`
	ConnectedAt  string `json:"connected_at,omitempty"`
	LastSeenAt   string `json:"last_seen_at,omitempty"`
}

// TunnelTask is one request the daemon executes against its local handler.
type TunnelTask struct {
	ID      string            `json:"id"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    []byte            `json:"body,omitempty"`
}

// TunnelResult is the daemon's response to a task.
type TunnelResult struct {
	ID      string            `json:"id"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    []byte            `json:"body,omitempty"`
	Error   string            `json:"error,omitempty"`
}

func newID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

// Store is the CP's whole state for CP-0 — JSON-persisted like the
// daemon's state.json (SQLite+Litestream per the design doc when the CP
// grows real durability needs in CP-2).
type Store struct {
	mu       sync.Mutex
	path     string
	Accounts map[string]Account      `json:"accounts"`
	Orgs     map[string]Org          `json:"orgs"`
	Links    map[string]Link         `json:"links"`
	Daemons  map[string]LinkedDaemon `json:"daemons"`

	// pending tunnel work — in-memory only, not persisted
	tasks   map[string]chan TunnelResult
	queues  map[string][]TunnelTask // daemonID → pending tasks
	results map[string]TunnelResult
	// repoIndex maps repo full_name → daemonID — populated by daemon
	// binding events so the webhook relay can route deliveries.
	repoIndex map[string]string
	subs      map[string]Subscription
	metering  []MeteredSpend
	buckets   map[string]ManagedBucket
	// placements records where each org/app was last deployed —
	// the CP-3 "App.placement" equivalent until CP grows app records.
	placements map[string]Placement
}

// persisted is the durable snapshot — everything except the
// in-memory tunnel machinery (tasks/queues/results).
type persisted struct {
	Accounts   map[string]Account       `json:"accounts"`
	Orgs       map[string]Org           `json:"orgs"`
	Links      map[string]Link          `json:"links"`
	Daemons    map[string]LinkedDaemon  `json:"daemons"`
	RepoIndex  map[string]string        `json:"repo_index"`
	Subs       map[string]Subscription  `json:"subs"`
	Metering   []MeteredSpend           `json:"metering"`
	Buckets    map[string]ManagedBucket `json:"buckets"`
	Placements map[string]Placement     `json:"placements"`
}

func NewStore(path string) *Store {
	s := &Store{
		path:       path,
		Accounts:   make(map[string]Account),
		Orgs:       make(map[string]Org),
		Links:      make(map[string]Link),
		Daemons:    make(map[string]LinkedDaemon),
		tasks:      make(map[string]chan TunnelResult),
		queues:     make(map[string][]TunnelTask),
		results:    make(map[string]TunnelResult),
		repoIndex:  make(map[string]string),
		subs:       make(map[string]Subscription),
		buckets:    make(map[string]ManagedBucket),
		placements: make(map[string]Placement),
	}
	s.load()
	return s
}

// load restores durable state from path (no-op when unset or absent).
func (s *Store) load() {
	if s.path == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return // fresh state
	}
	var p persisted
	if json.Unmarshal(raw, &p) != nil {
		return // corrupt state file — start clean rather than refuse
	}
	if p.Accounts != nil {
		s.Accounts = p.Accounts
	}
	if p.Orgs != nil {
		s.Orgs = p.Orgs
	}
	if p.Links != nil {
		s.Links = p.Links
	}
	if p.Daemons != nil {
		s.Daemons = p.Daemons
	}
	if p.RepoIndex != nil {
		s.repoIndex = p.RepoIndex
	}
	if p.Subs != nil {
		s.subs = p.Subs
	}
	if p.Metering != nil {
		s.metering = p.Metering
	}
	if p.Buckets != nil {
		s.buckets = p.Buckets
	}
	if p.Placements != nil {
		s.placements = p.Placements
	}
}

// persistLocked writes the durable snapshot atomically. Caller holds s.mu.
func (s *Store) persistLocked() {
	if s.path == "" {
		return
	}
	raw, err := json.Marshal(persisted{
		Accounts: s.Accounts, Orgs: s.Orgs, Links: s.Links,
		Daemons: s.Daemons, RepoIndex: s.repoIndex, Subs: s.subs,
		Metering: s.metering, Buckets: s.buckets, Placements: s.placements,
	})
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.path), 0o700)
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.path)
}

func (s *Store) CreateAccount(email string) (Account, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, err := mintSecretWithPrefix("sc_acct")
	if err != nil {
		return Account{}, ""
	}
	a := Account{ID: newID("acct"), Email: email,
		TokenSHA256: hashSecret(token),
		CreatedAt:   time.Now().UTC().Format(time.RFC3339)}
	s.Accounts[a.ID] = a
	s.persistLocked()
	return a, token
}

// AuthenticateAccount resolves an sc_acct_* bearer token to its account.
func (s *Store) AuthenticateAccount(token string) *Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := hashSecret(token)
	for _, a := range s.Accounts {
		if a.TokenSHA256 == h {
			acct := a
			return &acct
		}
	}
	return nil
}

// OrgOwnedBy returns the org if it belongs to the account.
func (s *Store) OrgOwnedBy(accountID, orgID string) *Org {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.Orgs {
		if o.ID == orgID && o.AccountID == accountID {
			org := o
			return &org
		}
	}
	return nil
}

// OrgByNameForAccount resolves an org by its name scoped to an account.
func (s *Store) OrgByNameForAccount(accountID, name string) *Org {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.Orgs {
		if o.Name == name && o.AccountID == accountID {
			org := o
			return &org
		}
	}
	return nil
}

// OrgForAccount resolves an org reference — the org_* id or the org name —
// scoped to an account. User-facing inputs (deploy targets, query params,
// request bodies) accept either form; an id wins over a colliding name.
func (s *Store) OrgForAccount(accountID, ref string) *Org {
	if org := s.OrgOwnedBy(accountID, ref); org != nil {
		return org
	}
	return s.OrgByNameForAccount(accountID, ref)
}

// OnlineDaemonForOrg returns a linked daemon for the org that polled
// recently (liveness window 90s).
func (s *Store) OnlineDaemonForOrg(orgID string) *LinkedDaemon {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := time.Now().Add(-90 * time.Second)
	for _, d := range s.Daemons {
		if d.OrgID != orgID {
			continue
		}
		seen, err := time.Parse(time.RFC3339, d.LastSeenAt)
		if err == nil && seen.After(cutoff) {
			daemon := d
			return &daemon
		}
	}
	return nil
}

// NoteSeen updates a daemon's liveness timestamp (called on tunnel poll).
func (s *Store) NoteSeen(daemonID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.Daemons[daemonID]; ok {
		d.LastSeenAt = time.Now().UTC().Format(time.RFC3339)
		s.Daemons[daemonID] = d
	}
}

// TrackBinding records repo→daemon routing learned from daemon events.
func (s *Store) TrackBinding(daemonID, repo, action string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if action == "remove" {
		delete(s.repoIndex, repo)
	} else {
		s.repoIndex[repo] = daemonID
	}
	s.persistLocked()
}

// ReplaceBindingsFor swaps a daemon's repo-index entries for the reported
// set — heals both missed adds and missed removes after a CP outage.
func (s *Store) ReplaceBindingsFor(daemonID string, repos []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for repo, id := range s.repoIndex {
		if id == daemonID {
			delete(s.repoIndex, repo)
		}
	}
	for _, repo := range repos {
		s.repoIndex[repo] = daemonID
	}
	s.persistLocked()
}

// OrgByID returns the org or nil.
func (s *Store) OrgByID(orgID string) *Org {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.Orgs[orgID]
	if !ok {
		return nil
	}
	org := o
	return &org
}

// DaemonByID returns a registered daemon or nil.
func (s *Store) DaemonByID(daemonID string) *LinkedDaemon {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.Daemons[daemonID]
	if !ok {
		return nil
	}
	daemon := d
	return &daemon
}

// DaemonForRepo resolves a repo full_name to its linked daemon.
func (s *Store) DaemonForRepo(repo string) *LinkedDaemon {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.repoIndex[repo]
	if !ok {
		return nil
	}
	d, ok := s.Daemons[id]
	if !ok {
		return nil
	}
	daemon := d
	return &daemon
}

func (s *Store) CreateOrg(accountID, name, compute string) (Org, error) {
	if compute == "" {
		compute = "linked"
	}
	if compute != "linked" && compute != "hosted" {
		return Org{}, fmt.Errorf("compute must be linked|hosted, got %q", compute)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.Accounts[accountID]; !ok {
		return Org{}, fmt.Errorf("account %s not found", accountID)
	}
	for _, o := range s.Orgs {
		if o.AccountID == accountID && o.Name == name {
			return Org{}, fmt.Errorf("org name %q already exists for account", name)
		}
	}
	o := Org{ID: newID("org"), Name: name, AccountID: accountID, Compute: compute,
		CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	s.Orgs[o.ID] = o
	s.persistLocked()
	return o, nil
}

// CreateLink mints a one-time pairing code (10min TTL).
func (s *Store) CreateLink(orgID string) (Link, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.Orgs[orgID]; !ok {
		return Link{}, fmt.Errorf("org %s not found", orgID)
	}
	code := make([]byte, 4)
	_, _ = rand.Read(code)
	l := Link{Code: hex.EncodeToString(code), OrgID: orgID,
		ExpiresAt: time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)}
	s.Links[l.Code] = l
	s.persistLocked()
	return l, nil
}

// RelayToken is the CP-minted org-scoped credential pushed to the daemon
// at link time — relayed requests present it, so CP traffic gets real
// tenant isolation rather than a god-mode side channel.
type RelayToken struct {
	Record RelayTokenRecord `json:"record"`
	Secret string           `json:"secret"` // plaintext — daemon stores only its sha
}

// RelayTokenRecord mirrors the daemon's TokenRecord (daemon/tokens.go).
type RelayTokenRecord struct {
	ID           string `json:"id"`
	Label        string `json:"label,omitempty"`
	OrgScope     string `json:"org_scope"`
	SecretSHA256 string `json:"secret_sha256"`
	CreatedAt    string `json:"created_at"`
}

// Registration is what a daemon receives for a pairing code.
type Registration struct {
	Daemon LinkedDaemon `json:"daemon"`
	Secret string       `json:"secret"`
	Relay  RelayToken   `json:"relay"`
}

// RegisterDaemon exchanges a pairing code for a daemon credential plus a
// CP-minted relay token. Plaintext secrets return once; hashes persist.
func (s *Store) RegisterDaemon(code, label string) (Registration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.Links[code]
	if !ok {
		return Registration{}, ErrPairingExpired
	}
	exp, err := time.Parse(time.RFC3339, l.ExpiresAt)
	if err != nil || time.Now().UTC().After(exp) {
		return Registration{}, ErrPairingExpired
	}
	org, ok := s.Orgs[l.OrgID]
	if !ok {
		return Registration{}, ErrDaemonMissing
	}
	secret, err := mintSecret()
	if err != nil {
		return Registration{}, err
	}
	relaySecret, err := mintSecret()
	if err != nil {
		return Registration{}, err
	}
	role := "byo"
	if org.Compute == "hosted" {
		role = "worker"
	}
	d := LinkedDaemon{ID: newID("daemon"), OrgID: l.OrgID, Label: label,
		Role: role, SecretSHA256: hashSecret(secret), RelaySecret: relaySecret}
	s.Daemons[d.ID] = d
	delete(s.Links, code) // one-time use
	s.persistLocked()
	return Registration{
		Daemon: d,
		Secret: secret,
		Relay: RelayToken{
			Secret: relaySecret,
			Record: RelayTokenRecord{
				ID:           newID("tok"),
				Label:        "cp-relay",
				OrgScope:     org.Name,
				SecretSHA256: hashSecret(relaySecret),
				CreatedAt:    time.Now().UTC().Format(time.RFC3339),
			},
		},
	}, nil
}

// Authenticate resolves a daemon's presented credential.
func (s *Store) Authenticate(daemonID, secret string) (*LinkedDaemon, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.Daemons[daemonID]
	if !ok {
		return nil, ErrDaemonMissing
	}
	if d.SecretSHA256 != hashSecret(secret) {
		return nil, ErrDaemonMissing
	}
	d.LastSeenAt = time.Now().UTC().Format(time.RFC3339)
	s.Daemons[daemonID] = d
	return &d, nil
}

// --- tunnel work queue ------------------------------------------------

// Enqueue queues a task for a daemon and returns a channel the relay
// handler waits on. One waiter per task ID.
func (s *Store) Enqueue(daemonID string, task TunnelTask) (<-chan TunnelResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.Daemons[daemonID]; !ok {
		return nil, ErrDaemonMissing
	}
	ch := make(chan TunnelResult, 1)
	s.tasks[task.ID] = ch
	s.queues[daemonID] = append(s.queues[daemonID], task)
	return ch, nil
}

// Poll returns the next task for a daemon, or nil if none within wait.
// The long-poll: hold the request until a task lands or wait elapses.
func (s *Store) Poll(daemonID string, wait time.Duration) *TunnelTask {
	return s.PollCtx(context.Background(), daemonID, wait)
}

// PollCtx is Poll but returns nil early when ctx is done (client disconnect).
func (s *Store) PollCtx(ctx context.Context, daemonID string, wait time.Duration) *TunnelTask {
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil
		}
		s.mu.Lock()
		if q := s.queues[daemonID]; len(q) > 0 {
			task := q[0]
			s.queues[daemonID] = q[1:]
			s.mu.Unlock()
			return &task
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(15 * time.Millisecond):
		}
	}
	return nil
}

// Resolve delivers a daemon's response to the waiting relay.
func (s *Store) Resolve(daemonID string, res TunnelResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.tasks[res.ID]
	if !ok {
		return ErrNoTunnelTask
	}
	delete(s.tasks, res.ID)
	ch <- res
	return nil
}

// CancelWaiters drops all waiters for a daemon (link teardown).
func (s *Store) CancelWaiters(daemonID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.queues, daemonID)
}

func mintSecret() (string, error) {
	return mintSecretWithPrefix("sc_cp")
}

func mintSecretWithPrefix(prefix string) (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + "_" + hex.EncodeToString(buf), nil
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// Placement is where an org/app was last deployed (CP-3).
type Placement struct {
	OrgID     string `json:"org_id"`
	AppName   string `json:"app_name"`
	DaemonID  string `json:"daemon_id"`
	Role      string `json:"role"`
	ReleaseID string `json:"release_id"`
	At        string `json:"at"`
}

// RecordPlacement stores the latest deploy placement for an org/app.
func (s *Store) RecordPlacement(p Placement) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.At = time.Now().UTC().Format(time.RFC3339)
	s.placements[p.OrgID+"/"+p.AppName] = p
	s.persistLocked()
}

// PlacementFor returns the last placement for an org/app.
func (s *Store) PlacementFor(orgID, appName string) *Placement {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.placements[orgID+"/"+appName]
	if !ok {
		return nil
	}
	out := p
	return &out
}

// PlacementsForOrg lists every app's latest placement for the org.
func (s *Store) PlacementsForOrg(orgID string) []Placement {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Placement
	for k, p := range s.placements {
		if strings.HasPrefix(k, orgID+"/") {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AppName < out[j].AppName })
	return out
}
