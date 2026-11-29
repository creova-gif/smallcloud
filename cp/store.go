// Package cp is the smallcloud control plane (hosted tier): accounts,
// orgs, daemon links, and the tunnel that relays requests to linked
// BYO daemons (hosted-control-plane.md).
package cp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	ID        string `json:"id"`
	Email     string `json:"email"`
	CreatedAt string `json:"created_at"`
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
	SecretSHA256 string `json:"secret_sha256"`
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
}

func NewStore(path string) *Store {
	return &Store{
		path:     path,
		Accounts: make(map[string]Account),
		Orgs:     make(map[string]Org),
		Links:    make(map[string]Link),
		Daemons:  make(map[string]LinkedDaemon),
		tasks:    make(map[string]chan TunnelResult),
		queues:   make(map[string][]TunnelTask),
		results:  make(map[string]TunnelResult),
	}
}

func (s *Store) CreateAccount(email string) Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := Account{ID: newID("acct"), Email: email, CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	s.Accounts[a.ID] = a
	return a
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
	o := Org{ID: newID("org"), Name: name, AccountID: accountID, Compute: compute,
		CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	s.Orgs[o.ID] = o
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
	return l, nil
}

// RegisterDaemon exchanges a pairing code for a daemon credential. The
// plaintext secret returns once; only its hash persists.
func (s *Store) RegisterDaemon(code, label string) (LinkedDaemon, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.Links[code]
	if !ok {
		return LinkedDaemon{}, "", ErrPairingExpired
	}
	exp, err := time.Parse(time.RFC3339, l.ExpiresAt)
	if err != nil || time.Now().UTC().After(exp) {
		return LinkedDaemon{}, "", ErrPairingExpired
	}
	secret, err := mintSecret()
	if err != nil {
		return LinkedDaemon{}, "", err
	}
	d := LinkedDaemon{ID: newID("daemon"), OrgID: l.OrgID, Label: label,
		SecretSHA256: hashSecret(secret)}
	s.Daemons[d.ID] = d
	delete(s.Links, code) // one-time use
	return d, secret, nil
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
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "sc_cp_" + hex.EncodeToString(buf), nil
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
