// Package cp is the smallcloud control plane (hosted tier): accounts,
// orgs, daemon links, and the tunnel that relays requests to linked
// BYO daemons (hosted-control-plane.md).
package cp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/creova-gif/smallcloud/pkg/config"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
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

// stateBackend is the durable-state seam (ADR-013). The Store keeps every
// collection in memory — reads, auth, and the tunnel machinery never touch
// the backend — and persists the whole snapshot on each mutation. JSON file
// is the single-node default; SQLite (WAL) is the dogfooded step toward the
// design doc's SQLite+Litestream preference, and a Postgres backend slots
// into the same two-method interface when multi-writer scale demands it.
type stateBackend interface {
	Load() (*persisted, error)
	Save(p *persisted) error
}

// versionedBackend is implemented by backends that share durable state
// across CP processes (SQLite WAL, Postgres). The __version__ row in
// cp_state bumps inside every Save transaction, giving read replicas a
// cheap change signal that travels atomically with the snapshot.
type versionedBackend interface {
	stateBackend
	Version() (int64, error)
}

// ErrUnversioned marks backends that cannot support read replicas —
// the JSON file store is single-node, so a reader role on it would
// silently never see writes.
var ErrUnversioned = errors.New("state backend does not support versioning (read replicas require sqlite or postgres)")

// cpVersionKey is the cp_state row holding the snapshot write counter.
// Load ignores it — it only decodes keys in snapshotKeys.
const cpVersionKey = "__version__"

// cpBumpVersionSQL increments the version row inside a Save transaction.
// CAST keeps the TEXT column honest on both engines.
const cpBumpVersionSQL = `INSERT INTO cp_state (key, value) VALUES ('` + cpVersionKey + `', '1')
	ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)`

// cpReadVersion returns the durable write counter (0 before the first
// Save). Missing row is version 0, not an error — legacy databases
// simply start counting at the next write.
func cpReadVersion(db *sql.DB) (int64, error) {
	var v string
	err := db.QueryRow(`SELECT value FROM cp_state WHERE key = '` + cpVersionKey + `'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
}

func (b *sqliteBackend) Version() (int64, error)   { return cpReadVersion(b.db) }
func (b *postgresBackend) Version() (int64, error) { return cpReadVersion(b.db) }

// Store is the CP's whole state for CP-0 — JSON-persisted like the
// daemon's state.json, pluggable via SMALLCLOUD_CP_STORE (ADR-013).
type Store struct {
	mu       sync.Mutex
	backend  stateBackend
	Accounts map[string]Account      `json:"accounts"`
	Orgs     map[string]Org          `json:"orgs"`
	Links    map[string]Link         `json:"links"`
	Daemons  map[string]LinkedDaemon `json:"daemons"`

	// pending tunnel work — in-memory only, not persisted
	tasks      map[string]chan TunnelResult
	taskDaemon map[string]string       // taskID → daemonID (for teardown)
	queues     map[string][]TunnelTask // daemonID → pending tasks
	results    map[string]TunnelResult
	// repoIndex maps repo full_name → primary daemonID — populated by
	// daemon binding events so the webhook relay can route deliveries.
	repoIndex map[string]string
	// repoClaims maps repo → daemonID → claim time. Repo names are
	// self-asserted (any linked daemon can report any owner/repo), so
	// every claimant is kept and the webhook relay tries them in claim
	// order until one accepts the delivery's signature — first-come
	// squatting can delay but not permanently steal a repo's webhooks.
	repoClaims map[string]map[string]int64
	// repoVerified maps repo → daemonID → true once that claimant
	// returned 2xx for a webhook delivery — proof it holds the repo's
	// webhook secret. Once any live claimant is verified the relay
	// sends payloads only to verified claimants, so a squatter's
	// self-asserted claim cannot read deliveries meant for the owner.
	repoVerified map[string]map[string]bool
	// repoClaimProofs maps repo → daemonID → webhook-secret proof the
	// claimant reported with its binding. The CP cannot verify the HMAC
	// (the secret never leaves the daemon), but it CAN enforce
	// consistency: claimants presenting different proofs are contested
	// and receive nothing — a squatter without the repo's webhook
	// secret cannot match the real owner's proof.
	repoClaimProofs map[string]map[string]string
	// lastPersistErr records the most recent backend.Save failure for
	// callers that can't propagate it (void/bool signatures).
	lastPersistErr error
	subs           map[string]Subscription
	metering       []MeteredSpend
	buckets        map[string]ManagedBucket
	// placements records where each org/app was last deployed —
	// the CP-3 "App.placement" equivalent until CP grows app records.
	placements map[string]Placement
	// githubApps is the per-org GitHub App registry (EXP-F P2): the
	// App credentials from the manifest flow plus the installation
	// records that resolve repo→installation for token vending.
	githubApps map[string]OrgGitHubApp
	// Edge replica placement (P3a, ADR-014): wants are the primary
	// daemon's replication desires; assignments are the CP-issued
	// edge placements. Both keyed org/app (org *name*, app name).
	replicaWants       map[string]ReplicaWant
	replicaAssignments map[string]ReplicaAssignment
	// edgeReads records daemonID → last edge_reads capability
	// assertion (unix ts). In-memory: re-asserted every assignments
	// poll, so a restart costs one eligibility cycle.
	edgeReads map[string]int64
	// replicaSpecs caches relayed deploy specs in memory only — they
	// carry sealed app env and must never reach the durable snapshot.
	replicaSpecs map[string]cachedReplicaSpec
	// failoverReceipts is the bounded P3b evidence log (ADR-016):
	// fence→promote→demote timings per completed failover, capped at 50.
	failoverReceipts []FailoverReceipt
	// hostedEnabled mirrors Server.SetHostedEnabled for store-level
	// gates (replica auto-assign) that can't see the Server.
	hostedEnabled bool

	// loadErr records a backend Load failure. Durable state that cannot
	// be read must never be silently replaced by an empty snapshot —
	// callers check LoadErr and refuse to serve.
	loadErr error

	// readOnly marks a read-replica instance (SMALLCLOUD_CP_ROLE=reader,
	// docs/designs/cp-read-replicas.md): it serves GETs from memory and
	// refreshes from the versioned backend; mutations are refused at
	// the HTTP layer. version/versioned track the last applied durable
	// snapshot for Refresh().
	readOnly  bool
	versioned bool
	version   int64
}

// persisted is the durable snapshot — everything except the
// in-memory tunnel machinery (tasks/queues/results).
type persisted struct {
	Accounts     map[string]Account          `json:"accounts"`
	Orgs         map[string]Org              `json:"orgs"`
	Links        map[string]Link             `json:"links"`
	Daemons      map[string]LinkedDaemon     `json:"daemons"`
	RepoIndex    map[string]string           `json:"repo_index"`
	RepoClaims   map[string]map[string]int64 `json:"repo_claims,omitempty"`
	RepoVerified map[string]map[string]bool  `json:"repo_verified,omitempty"`
	// RepoClaimProofs maps repo → daemonID → the claimant's webhook
	// proof (HMAC of the repo name keyed by its webhook secret).
	RepoClaimProofs  map[string]map[string]string `json:"repo_claim_proofs,omitempty"`
	Subs             map[string]Subscription      `json:"subs"`
	Metering         []MeteredSpend               `json:"metering"`
	Buckets          map[string]ManagedBucket     `json:"buckets"`
	Placements       map[string]Placement         `json:"placements"`
	GitHubApps       map[string]OrgGitHubApp      `json:"github_apps,omitempty"`
	ReplicaWants     map[string]ReplicaWant       `json:"replica_wants,omitempty"`
	ReplicaAssigns   map[string]ReplicaAssignment `json:"replica_assignments,omitempty"`
	FailoverReceipts []FailoverReceipt            `json:"failover_receipts,omitempty"`
}

func NewStore(path string) *Store {
	return newStoreWithBackend(jsonFileBackend{path: path})
}

// NewStoreFromEnv resolves the backend from SMALLCLOUD_CP_STORE:
//
//	(unset)|json          → JSON file at statePath (default ~/.smallcloud-cp/state.json)
//	sqlite                → SQLite at statePath with .json → .db suffix
//	sqlite:<path>         → SQLite at <path> ('sqlite::memory:' for ephemeral)
//	postgres://…          → Postgres DSN URL (pgx); same snapshot semantics,
//	                        e.g. postgres://user:PASS@host:5432/db?sslmode=require
//
// SMALLCLOUD_CP_ROLE=reader marks a read replica (docs/designs/
// cp-read-replicas.md): GETs serve from memory, Refresh() pulls new
// snapshots, mutations are refused. Requires a versioned backend —
// json/file state cannot be shared, so reader+json is a startup error.
//
// Anything else is an error — a typo must not silently downgrade durability.
func NewStoreFromEnv(statePath string) (*Store, error) {
	spec := strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_STORE"))
	role := strings.ToLower(strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_ROLE")))
	if role != "" && role != "writer" && role != "reader" {
		return nil, fmt.Errorf("SMALLCLOUD_CP_ROLE: unknown role %q (want writer|reader)", role)
	}
	var s *Store
	var err error
	switch {
	case spec == "" || spec == "json":
		s = newStoreWithBackend(jsonFileBackend{path: statePath})
	case strings.HasPrefix(spec, "postgres://") || strings.HasPrefix(spec, "postgresql://"):
		var b *postgresBackend
		b, err = openPostgresBackend(spec)
		if err == nil {
			s = newStoreWithBackend(b)
		}
	case spec == "sqlite" || strings.HasPrefix(spec, "sqlite:"):
		if spec == "sqlite" {
			spec = "sqlite:" + strings.TrimSuffix(statePath, ".json") + ".db"
		}
		dbPath := strings.TrimPrefix(spec, "sqlite:")
		if dbPath == "" {
			err = errors.New("SMALLCLOUD_CP_STORE=sqlite: requires a path")
			break
		}
		var b *sqliteBackend
		b, err = openSQLiteBackend(dbPath)
		if err == nil {
			s = newStoreWithBackend(b)
		}
	default:
		err = fmt.Errorf("SMALLCLOUD_CP_STORE: unknown backend %q (want json|sqlite[:path]|postgres://dsn)", spec)
	}
	if err != nil {
		return nil, err
	}
	if err := s.LoadErr(); err != nil {
		return nil, err
	}
	if role == "reader" {
		if _, ok := s.backend.(versionedBackend); !ok {
			return nil, ErrUnversioned
		}
		s.readOnly = true
	}
	return s, nil
}

func newStoreWithBackend(b stateBackend) *Store {
	s := &Store{
		backend:         b,
		Accounts:        make(map[string]Account),
		Orgs:            make(map[string]Org),
		Links:           make(map[string]Link),
		Daemons:         make(map[string]LinkedDaemon),
		tasks:           make(map[string]chan TunnelResult),
		taskDaemon:      make(map[string]string),
		queues:          make(map[string][]TunnelTask),
		results:         make(map[string]TunnelResult),
		repoIndex:       make(map[string]string),
		repoClaims:      make(map[string]map[string]int64),
		repoVerified:    make(map[string]map[string]bool),
		repoClaimProofs: make(map[string]map[string]string),
		subs:            make(map[string]Subscription),
		buckets:         make(map[string]ManagedBucket),
		placements:      make(map[string]Placement),
		githubApps:      make(map[string]OrgGitHubApp),
		edgeReads:       make(map[string]int64),
		replicaSpecs:    make(map[string]cachedReplicaSpec),
	}
	s.load()
	return s
}

// LoadErr reports a durable-state read failure. A corrupt or unreadable
// state file must stop startup — booting empty and persisting would wipe
// every account, daemon credential, and subscription record.
func (s *Store) LoadErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadErr
}

// load restores durable state from the backend (fresh state on absence).
func (s *Store) load() {
	// Capture the durable version BEFORE loading: a save committing
	// between the two reads leaves version older than the snapshot,
	// which only costs one extra Refresh — never a skipped one.
	if vb, ok := s.backend.(versionedBackend); ok {
		s.versioned = true
		if v, err := vb.Version(); err == nil {
			s.version = v
		}
	}
	p, err := s.backend.Load()
	if err != nil {
		s.loadErr = err
		return
	}
	s.applyPersisted(p)
}

// applyPersisted copies a durable snapshot into the live maps. Caller
// holds s.mu (or runs during construction before the Store is shared).
// Nil collections keep their current value — same semantics as boot.
func (s *Store) applyPersisted(p *persisted) {
	if p == nil {
		return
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
	if p.RepoClaims != nil {
		s.repoClaims = p.RepoClaims
	} else {
		// Migrate pre-claims state: every indexed repo had exactly one
		// claimant — record it at time 0 (oldest, tried first).
		for repo, id := range s.repoIndex {
			s.repoClaims[repo] = map[string]int64{id: 0}
		}
	}
	if p.RepoVerified != nil {
		s.repoVerified = p.RepoVerified
	}
	if p.RepoClaimProofs != nil {
		s.repoClaimProofs = p.RepoClaimProofs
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
	if p.GitHubApps != nil {
		s.githubApps = p.GitHubApps
	}
	if p.ReplicaWants != nil {
		s.replicaWants = p.ReplicaWants
	}
	if p.ReplicaAssigns != nil {
		s.replicaAssignments = p.ReplicaAssigns
	}
	if p.FailoverReceipts != nil {
		s.failoverReceipts = p.FailoverReceipts
	}
}

// persistLocked writes the durable snapshot. Caller holds s.mu. Unlike the
// old silent-drop JSON path, backend failures are loud — a CP that can't
// persist must not look healthy. Error-returning callers propagate the
// failure; void callers record it in lastPersistErr for health surfacing.
func (s *Store) persistLocked() error {
	err := s.backend.Save(&persisted{
		Accounts: s.Accounts, Orgs: s.Orgs, Links: s.Links,
		Daemons: s.Daemons, RepoIndex: s.repoIndex, RepoClaims: s.repoClaims,
		RepoVerified: s.repoVerified, RepoClaimProofs: s.repoClaimProofs,
		Subs:     s.subs,
		Metering: s.metering, Buckets: s.buckets, Placements: s.placements,
		GitHubApps:   s.githubApps,
		ReplicaWants: s.replicaWants, ReplicaAssigns: s.replicaAssignments,
		FailoverReceipts: s.failoverReceipts,
	})
	if err != nil {
		s.lastPersistErr = err
		fmt.Fprintf(os.Stderr, "smallcloud-cp: state persist failed: %v\n", err)
	} else {
		s.lastPersistErr = nil
	}
	return err
}

// PersistErr reports the most recent snapshot-write failure, if any.
func (s *Store) PersistErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPersistErr
}

// IsReadOnly reports whether this Store is a read replica
// (SMALLCLOUD_CP_ROLE=reader): it serves GETs from memory, refreshes
// from the versioned backend, and refuses mutations at the HTTP layer.
func (s *Store) IsReadOnly() bool { return s.readOnly }

// StateVersion reports the durable snapshot version this Store last
// loaded or applied — the observable replica-lag signal on /healthz.
func (s *Store) StateVersion() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

// Refresh reloads durable state when the backend version advanced.
// Read replicas call it on a ticker; writers never need it (their
// memory is authoritative). Version is polled BEFORE Load so a save
// committing mid-refresh costs one extra poll, never a skipped update.
// In-memory-only machinery (tunnel tasks/queues/results) is untouched.
func (s *Store) Refresh() error {
	vb, ok := s.backend.(versionedBackend)
	if !ok {
		return ErrUnversioned
	}
	v, err := vb.Version()
	if err != nil {
		return err
	}
	s.mu.Lock()
	if !s.versioned || v == s.version {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	p, err := s.backend.Load()
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.applyPersisted(p)
	s.version = v
	s.mu.Unlock()
	return nil
}

// --- backends ---------------------------------------------------------

// jsonFileBackend is the original single-file snapshot store.
type jsonFileBackend struct {
	path string
}

func (b jsonFileBackend) Load() (*persisted, error) {
	if b.path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(b.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil // fresh state
		}
		return nil, fmt.Errorf("read state file: %w", err)
	}
	var p persisted
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("decode state file %s: %w", b.path, err)
	}
	return &p, nil
}

// Save writes the durable snapshot atomically (tmp + rename).
func (b jsonFileBackend) Save(p *persisted) error {
	if b.path == "" {
		return nil
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
		return err
	}
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, b.path)
}

// sqliteBackend persists each persisted-collection as a JSON blob under a
// stable key in a single table — same snapshot semantics as the JSON file,
// but in WAL-mode SQLite (dogfooding the design doc's preferred engine and
// leaving the door open to Litestream replication and per-entity tables).
type sqliteBackend struct {
	db   *sql.DB
	path string
}

// chmodSQLiteFiles tightens the db and its WAL sidecars to owner-only —
// the sqlite driver creates them with umask defaults (0644), which would
// expose account tokens and org secrets to other local users, unlike the
// JSON backend's 0600 snapshot.
func chmodSQLiteFiles(path string) {
	if path == "" || path == ":memory:" {
		return
	}
	real := strings.TrimPrefix(path, "file:")
	if i := strings.IndexByte(real, '?'); i >= 0 {
		real = real[:i]
	}
	for _, p := range []string{real, real + "-wal", real + "-shm"} {
		_ = os.Chmod(p, 0o600)
	}
}

func openSQLiteBackend(path string) (*sqliteBackend, error) {
	dsn := path
	if path == ":memory:" {
		dsn = "file:smallcloud-cp-mem?mode=memory&cache=shared"
	} else {
		// sqlite doesn't create parent dirs — a nested SMALLCLOUD_CP_STORE
		// path would fail at first write with a confusing error.
		if dir := filepath.Dir(strings.SplitN(strings.TrimPrefix(path, "file:"), "?", 2)[0]); dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("create sqlite dir: %w", err)
			}
		}
		if !strings.HasPrefix(path, "file:") {
			dsn = "file:" + path
		}
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn += sep + "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	// Single connection: writes are already serialized by Store.mu, and this
	// keeps :memory: databases alive and SQLITE_BUSY impossible.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS cp_state (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("init sqlite %s: %w", path, err)
	}
	chmodSQLiteFiles(path)
	return &sqliteBackend{db: db, path: path}, nil
}

// snapshotKeys maps each persisted field to its row key, in write order.
// Shared by the SQLite and Postgres backends — both store every collection
// as a JSON blob under a stable key in a single cp_state table.
var snapshotKeys = []struct {
	key string
	get func(*persisted) any
	set func(*persisted, []byte) error
}{
	{"accounts", func(p *persisted) any { return p.Accounts }, func(p *persisted, b []byte) error { return json.Unmarshal(b, &p.Accounts) }},
	{"orgs", func(p *persisted) any { return p.Orgs }, func(p *persisted, b []byte) error { return json.Unmarshal(b, &p.Orgs) }},
	{"links", func(p *persisted) any { return p.Links }, func(p *persisted, b []byte) error { return json.Unmarshal(b, &p.Links) }},
	{"daemons", func(p *persisted) any { return p.Daemons }, func(p *persisted, b []byte) error { return json.Unmarshal(b, &p.Daemons) }},
	{"repo_index", func(p *persisted) any { return p.RepoIndex }, func(p *persisted, b []byte) error { return json.Unmarshal(b, &p.RepoIndex) }},
	{"repo_claims", func(p *persisted) any { return p.RepoClaims }, func(p *persisted, b []byte) error { return json.Unmarshal(b, &p.RepoClaims) }},
	{"repo_verified", func(p *persisted) any { return p.RepoVerified }, func(p *persisted, b []byte) error { return json.Unmarshal(b, &p.RepoVerified) }},
	{"repo_claim_proofs", func(p *persisted) any { return p.RepoClaimProofs }, func(p *persisted, b []byte) error { return json.Unmarshal(b, &p.RepoClaimProofs) }},
	{"subs", func(p *persisted) any { return p.Subs }, func(p *persisted, b []byte) error { return json.Unmarshal(b, &p.Subs) }},
	{"metering", func(p *persisted) any { return p.Metering }, func(p *persisted, b []byte) error { return json.Unmarshal(b, &p.Metering) }},
	{"buckets", func(p *persisted) any { return p.Buckets }, func(p *persisted, b []byte) error { return json.Unmarshal(b, &p.Buckets) }},
	{"placements", func(p *persisted) any { return p.Placements }, func(p *persisted, b []byte) error { return json.Unmarshal(b, &p.Placements) }},
}

func (b *sqliteBackend) Load() (*persisted, error) {
	rows, err := b.db.Query(`SELECT key, value FROM cp_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	p := &persisted{}
	for rows.Next() {
		var key, val string
		if err := rows.Scan(&key, &val); err != nil {
			return nil, err
		}
		for _, col := range snapshotKeys {
			if col.key != key {
				continue
			}
			if err := col.set(p, []byte(val)); err != nil {
				return nil, fmt.Errorf("decode %s: %w", key, err)
			}
		}
	}
	return p, rows.Err()
}

// Save upserts every collection in one transaction — a crash mid-write
// leaves the previous snapshot intact.
func (b *sqliteBackend) Save(p *persisted) error {
	tx, err := b.db.Begin()
	if err != nil {
		return err
	}
	for _, col := range snapshotKeys {
		raw, err := json.Marshal(col.get(p))
		if err != nil {
			tx.Rollback()
			return err
		}
		if _, err := tx.Exec(`INSERT INTO cp_state (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, col.key, string(raw)); err != nil {
			tx.Rollback()
			return err
		}
	}
	if _, err := tx.Exec(cpBumpVersionSQL); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// WAL sidecars are recreated on checkpoint — re-tighten after writes.
	chmodSQLiteFiles(b.path)
	return nil
}

// Close releases backend resources (SQLite handle); JSON is a no-op.
func (s *Store) Close() {
	if c, ok := s.backend.(interface{ Close() error }); ok {
		_ = c.Close()
	}
}

func (b *sqliteBackend) Close() error { return b.db.Close() }

func (b jsonFileBackend) Close() error { return nil }

// postgresBackend is the multi-writer store: same cp_state(key, value)
// snapshot table as SQLite, on Postgres via pgx. Writes stay serialized
// by Store.mu — Postgres buys shared-state durability and horizontal
// CP replicas later, not intra-process concurrency today.
type postgresBackend struct {
	db *sql.DB
}

func openPostgresBackend(dsn string) (*postgresBackend, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS cp_state (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`); err != nil {
		db.Close()
		return nil, fmt.Errorf("init postgres cp_state: %w", err)
	}
	return &postgresBackend{db: db}, nil
}

func (b *postgresBackend) Load() (*persisted, error) {
	rows, err := b.db.Query(`SELECT key, value FROM cp_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	p := &persisted{}
	for rows.Next() {
		var key, val string
		if err := rows.Scan(&key, &val); err != nil {
			return nil, err
		}
		for _, col := range snapshotKeys {
			if col.key != key {
				continue
			}
			if err := col.set(p, []byte(val)); err != nil {
				return nil, fmt.Errorf("decode %s: %w", key, err)
			}
		}
	}
	return p, rows.Err()
}

// Save upserts every collection in one transaction — same atomicity
// contract as the SQLite backend.
func (b *postgresBackend) Save(p *persisted) error {
	tx, err := b.db.Begin()
	if err != nil {
		return err
	}
	for _, col := range snapshotKeys {
		raw, err := json.Marshal(col.get(p))
		if err != nil {
			tx.Rollback()
			return err
		}
		if _, err := tx.Exec(`INSERT INTO cp_state (key, value) VALUES ($1, $2)
			ON CONFLICT(key) DO UPDATE SET value = EXCLUDED.value`, col.key, string(raw)); err != nil {
			tx.Rollback()
			return err
		}
	}
	if _, err := tx.Exec(cpBumpVersionSQL); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (b *postgresBackend) Close() error { return b.db.Close() }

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
		if subtle.ConstantTimeCompare([]byte(a.TokenSHA256), []byte(h)) == 1 {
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

// DaemonsForOrg returns every daemon ever linked to the org, sorted by
// ID — liveness-agnostic (export needs the full set to declare
// unreachable sources honestly).
func (s *Store) DaemonsForOrg(orgID string) []*LinkedDaemon {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*LinkedDaemon
	for _, d := range s.Daemons {
		if d.OrgID == orgID {
			d := d
			out = append(out, &d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// OnlineDaemonsForOrg returns every linked daemon for the org that
// polled within the liveness window, sorted by ID — the deterministic
// fan-out order for multi-daemon org export (MOAT-SWITCH-03).
func (s *Store) OnlineDaemonsForOrg(orgID string) []*LinkedDaemon {
	s.mu.Lock()
	defer s.mu.Unlock()
	cutoff := time.Now().Add(-90 * time.Second)
	var out []*LinkedDaemon
	for _, d := range s.Daemons {
		if d.OrgID != orgID {
			continue
		}
		seen, err := time.Parse(time.RFC3339, d.LastSeenAt)
		if err == nil && seen.After(cutoff) {
			d := d
			out = append(out, &d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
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

// maxRepoClaimLen bounds a repo full_name ("owner/name") accepted into
// repoClaims — daemon-reported strings are self-asserted and otherwise
// grow persisted CP state without limit.
const maxRepoClaimLen = 200

// maxRepoClaimsPerDaemon and maxRepoClaimsTotal bound repoClaims the same
// way maxMeteringRows bounds the spend ledger: a registered daemon can
// self-serve a credential and then grow state.json without limit.
const (
	maxRepoClaimsPerDaemon = 256
	maxRepoClaimsTotal     = 8192
)

// validRepoClaim reports whether repo is a plausible "owner/name" pair —
// two dot/dash/underscore/alnum segments, nothing else.
func validRepoClaim(repo string) bool {
	if repo == "" || len(repo) > maxRepoClaimLen {
		return false
	}
	parts := strings.Split(repo, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	for _, p := range parts {
		for _, c := range p {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
				c == '-' || c == '_' || c == '.') {
				return false
			}
		}
	}
	return true
}

// repoClaimRoomLocked reports whether daemonID may claim repo under the
// per-daemon and global caps. Caller holds s.mu.
func (s *Store) repoClaimRoomLocked(daemonID, repo string) bool {
	if !validRepoClaim(repo) {
		return false
	}
	if _, claimed := s.repoClaims[repo][daemonID]; claimed {
		return true // refresh of an existing claim is always allowed
	}
	if _, exists := s.repoClaims[repo]; !exists && len(s.repoClaims) >= maxRepoClaimsTotal {
		return false
	}
	mine := 0
	for _, claims := range s.repoClaims {
		if _, ok := claims[daemonID]; ok {
			mine++
		}
	}
	return mine < maxRepoClaimsPerDaemon
}

// RepoClaim is one daemon-reported repo binding: the self-asserted repo
// name plus the claimant's webhook-secret proof — hex(HMAC-SHA256(
// webhookSecret, "smallcloud:repo-claim:"+repo)). The CP cannot verify
// the HMAC but enforces proof consistency across claimants.
type RepoClaim struct {
	Repo  string `json:"repo"`
	Proof string `json:"proof,omitempty"`
}

// TrackBinding records a daemon's claim on a repo for webhook routing.
// Repo names are self-asserted, so claims are additive: any live daemon
// may claim any repo, and every claimant is retained — the webhook
// relay tries claimants in order until one accepts the delivery's
// signature. A daemon may only withdraw its OWN claim. proof is the
// claimant's webhook-secret attestation (see RepoClaim); empty means
// the daemon has no webhook secret configured and cannot verify
// deliveries — such claims never receive payloads.
func (s *Store) TrackBinding(daemonID, repo, action string, proofs ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.Daemons[daemonID]; !ok {
		return fmt.Errorf("unknown daemon %s", daemonID)
	}
	proof := ""
	if len(proofs) > 0 {
		proof = proofs[0]
	}
	if action != "remove" && !s.repoClaimRoomLocked(daemonID, repo) {
		return fmt.Errorf("repo claim rejected: invalid name or claim limit reached")
	}
	claims := s.repoClaims[repo]
	if claims == nil {
		claims = make(map[string]int64)
		s.repoClaims[repo] = claims
	}
	if action == "remove" {
		if _, mine := claims[daemonID]; !mine {
			return fmt.Errorf("repo %s is not claimed by this daemon", repo)
		}
		delete(claims, daemonID)
		delete(s.repoClaimProofs[repo], daemonID)
		s.dropRepoVerifiedLocked(repo, daemonID)
	} else {
		claims[daemonID] = time.Now().Unix()
		if proof != "" {
			if s.repoClaimProofs[repo] == nil {
				s.repoClaimProofs[repo] = make(map[string]string)
			}
			s.repoClaimProofs[repo][daemonID] = proof
		} else {
			delete(s.repoClaimProofs[repo], daemonID)
		}
	}
	s.recomputeRepoPrimaryLocked(repo)
	return s.persistLocked()
}

// dropRepoVerifiedLocked clears a removed claim's verified flag so a
// re-claim starts unverified again. Caller holds s.mu.
func (s *Store) dropRepoVerifiedLocked(repo, daemonID string) {
	if v, ok := s.repoVerified[repo]; ok {
		delete(v, daemonID)
		if len(v) == 0 {
			delete(s.repoVerified, repo)
		}
	}
}

// MarkRepoVerified records that daemonID accepted (2xx) a webhook
// delivery for repo — proof it holds the repo's webhook secret, since
// only the real endpoint can produce a valid signature. Verified
// claimants then exclusively receive that repo's payloads.
func (s *Store) MarkRepoVerified(repo, daemonID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.repoClaims[repo][daemonID]; !ok {
		return
	}
	v := s.repoVerified[repo]
	if v == nil {
		v = make(map[string]bool)
		s.repoVerified[repo] = v
	}
	if !v[daemonID] {
		v[daemonID] = true
		s.persistLocked()
	}
}

// recomputeRepoPrimaryLocked sets repoIndex[repo] to the earliest live
// claimant (ties by daemon ID for determinism) and drops empty claims.
// Caller holds s.mu.
func (s *Store) recomputeRepoPrimaryLocked(repo string) {
	claims := s.repoClaims[repo]
	bestID := ""
	var bestT int64 = 1<<63 - 1
	for id, t := range claims {
		if _, ok := s.Daemons[id]; !ok {
			delete(claims, id)
			delete(s.repoClaimProofs[repo], id)
			s.dropRepoVerifiedLocked(repo, id)
			continue
		}
		if t < bestT || (t == bestT && id < bestID) {
			bestT, bestID = t, id
		}
	}
	if len(claims) == 0 {
		delete(s.repoClaims, repo)
		delete(s.repoVerified, repo)
		delete(s.repoClaimProofs, repo)
		delete(s.repoIndex, repo)
		return
	}
	s.repoIndex[repo] = bestID
}

// ReplaceBindingsFor reconciles a daemon's repo claims with the set it
// reports — adds newly bound repos, withdraws claims for repos it no
// longer binds. Other daemons' claims are never touched.
func (s *Store) ReplaceBindingsFor(daemonID string, claims []RepoClaim) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.Daemons[daemonID]; !ok {
		return
	}
	want := make(map[string]RepoClaim, len(claims))
	for _, c := range claims {
		if validRepoClaim(c.Repo) {
			want[c.Repo] = c // last write wins on duplicate repo reports
		}
	}
	for repo, repoClaims := range s.repoClaims {
		if _, mine := repoClaims[daemonID]; mine {
			if _, keep := want[repo]; !keep {
				delete(repoClaims, daemonID)
				delete(s.repoClaimProofs[repo], daemonID)
				s.dropRepoVerifiedLocked(repo, daemonID)
				s.recomputeRepoPrimaryLocked(repo)
			}
		}
	}
	now := time.Now().Unix()
	for repo, c := range want {
		if !s.repoClaimRoomLocked(daemonID, repo) {
			continue // invalid name or claim cap — skip, don't grow state
		}
		repoClaims := s.repoClaims[repo]
		if repoClaims == nil {
			repoClaims = make(map[string]int64)
			s.repoClaims[repo] = repoClaims
		}
		repoClaims[daemonID] = now
		if c.Proof != "" {
			if s.repoClaimProofs[repo] == nil {
				s.repoClaimProofs[repo] = make(map[string]string)
			}
			s.repoClaimProofs[repo][daemonID] = c.Proof
		} else {
			delete(s.repoClaimProofs[repo], daemonID)
		}
		s.recomputeRepoPrimaryLocked(repo)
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

// removeDaemonLocked deletes a daemon and everything routed through it —
// repo bindings, queued tunnel tasks, waiters. Caller holds s.mu.
func (s *Store) removeDaemonLocked(daemonID string) {
	delete(s.Daemons, daemonID)
	for repo, claims := range s.repoClaims {
		if _, mine := claims[daemonID]; mine {
			delete(claims, daemonID)
			delete(s.repoClaimProofs[repo], daemonID)
			s.dropRepoVerifiedLocked(repo, daemonID)
			s.recomputeRepoPrimaryLocked(repo)
		}
	}
	delete(s.queues, daemonID)
	for taskID, d := range s.taskDaemon {
		if d == daemonID {
			delete(s.tasks, taskID)
			delete(s.taskDaemon, taskID)
		}
	}
}

// RemoveDaemon deletes a daemon registration — its credential and relay
// secret stop working immediately. Used by operator unlink and daemon
// self-unlink.
func (s *Store) RemoveDaemon(daemonID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.Daemons[daemonID]; !ok {
		return false
	}
	s.removeDaemonLocked(daemonID)
	s.persistLocked()
	return true
}

// DaemonForRepo resolves a repo full_name to its primary claimant daemon.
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

// DaemonCandidatesForRepo returns every live daemon claiming repo,
// ordered by claim time (earliest first) — the webhook relay tries each
// until one accepts the delivery signature.
func (s *Store) DaemonCandidatesForRepo(repo string) []*LinkedDaemon {
	s.mu.Lock()
	defer s.mu.Unlock()
	claims := s.repoClaims[repo]
	if len(claims) == 0 {
		return nil
	}
	type cand struct {
		id string
		t  int64
	}
	cs := make([]cand, 0, len(claims))
	for id, t := range claims {
		if _, ok := s.Daemons[id]; ok {
			cs = append(cs, cand{id, t})
		}
	}
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].t != cs[j].t {
			return cs[i].t < cs[j].t
		}
		return cs[i].id < cs[j].id
	})
	// Proof consistency: a claim is only webhook-eligible when the
	// claimant presented a non-empty webhook-secret proof AND every
	// proven claimant agrees on a single proof value. The CP cannot
	// verify the HMAC itself, but a squatter without the repo's
	// webhook secret cannot reproduce the owner's proof — contested
	// proofs fail closed (no claimant gets payloads). Claims without
	// a proof (no webhook secret configured) can never verify a
	// delivery's signature, so they are never candidates.
	proofs := s.repoClaimProofs[repo]
	distinct := make(map[string]bool)
	proven := 0
	for _, c := range cs {
		if p := proofs[c.id]; p != "" {
			proven++
			distinct[p] = true
		}
	}
	if proven == 0 || len(distinct) > 1 {
		return nil
	}
	kept := cs[:0]
	for _, c := range cs {
		if proofs[c.id] != "" {
			kept = append(kept, c)
		}
	}
	cs = kept
	// Verified claimants (a past 2xx proves webhook-secret possession)
	// exclusively receive payloads once any exist — a squatter's
	// self-asserted claim must not read deliveries meant for the owner.
	// With none verified yet, every claimant is tried (bootstrap).
	if verified := s.repoVerified[repo]; len(verified) > 0 {
		kept := cs[:0]
		for _, c := range cs {
			if verified[c.id] {
				kept = append(kept, c)
			}
		}
		cs = kept
	}
	out := make([]*LinkedDaemon, 0, len(cs))
	for _, c := range cs {
		d := s.Daemons[c.id]
		cp := d
		out = append(out, &cp)
	}
	return out
}

func (s *Store) CreateOrg(accountID, name, compute string) (Org, error) {
	name = strings.TrimSpace(name)
	// Org.Name is the daemon tenant slug: it becomes the relay token's
	// OrgScope ("*" would mint a daemon-admin credential) and the org_id
	// on every relayed call, which the daemon validates with IsValidSlug.
	// Reject non-slug names here or the org is permanently broken.
	if !config.IsValidSlug(name) {
		return Org{}, fmt.Errorf("org name must be a lowercase slug (2-63 chars, [a-z0-9-_]), got %q", name)
	}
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
	if err := s.persistLocked(); err != nil {
		return Org{}, fmt.Errorf("persist org: %w", err)
	}
	return o, nil
}

// CreateLink mints a one-time pairing code (10min TTL).
func (s *Store) CreateLink(orgID string) (Link, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.Orgs[orgID]; !ok {
		return Link{}, fmt.Errorf("org %s not found", orgID)
	}
	// Sweep expired links — unused codes otherwise persist forever and
	// grow state without bound via repeated POST /v1/links.
	now := time.Now()
	for code, l := range s.Links {
		if exp, err := time.Parse(time.RFC3339, l.ExpiresAt); err == nil && now.After(exp) {
			delete(s.Links, code)
		}
	}
	// 128-bit pairing code — registration is unauthenticated, so the code
	// is the only secret; 32 bits is brute-forceable inside the TTL.
	code := make([]byte, 16)
	_, _ = rand.Read(code)
	l := Link{Code: hex.EncodeToString(code), OrgID: orgID,
		ExpiresAt: time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)}
	s.Links[l.Code] = l
	if err := s.persistLocked(); err != nil {
		return Link{}, fmt.Errorf("persist link: %w", err)
	}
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
	// Newest link wins for BYO orgs: a re-register must evict prior
	// daemon credentials or a stale or squatted credential keeps relay
	// access forever. Hosted workers are exempt — orgs may run several.
	if role == "byo" {
		for id := range s.Daemons {
			if id != d.ID && s.Daemons[id].OrgID == l.OrgID && s.Daemons[id].Role == "byo" {
				s.removeDaemonLocked(id)
			}
		}
	}
	s.Daemons[d.ID] = d
	delete(s.Links, code) // one-time use
	if err := s.persistLocked(); err != nil {
		return Registration{}, fmt.Errorf("persist registration: %w", err)
	}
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
	if subtle.ConstantTimeCompare([]byte(d.SecretSHA256), []byte(hashSecret(secret))) != 1 {
		return nil, ErrDaemonMissing
	}
	d.LastSeenAt = time.Now().UTC().Format(time.RFC3339)
	s.Daemons[daemonID] = d
	return &d, nil
}

// --- tunnel work queue ------------------------------------------------

// Bounds on in-memory tunnel work: without them a slow/dead daemon
// accumulates unbounded queued tasks and waiter channels.
const (
	maxTunnelQueuePerDaemon = 256
	maxTunnelTasks          = 4096
)

var (
	ErrTunnelQueueFull = errors.New("tunnel queue full")
	ErrTunnelTaskStale = errors.New("tunnel task already gone")
)

// Enqueue queues a task for a daemon and returns a channel the relay
// handler waits on. One waiter per task ID.
func (s *Store) Enqueue(daemonID string, task TunnelTask) (<-chan TunnelResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.Daemons[daemonID]; !ok {
		return nil, ErrDaemonMissing
	}
	if len(s.tasks) >= maxTunnelTasks || len(s.queues[daemonID]) >= maxTunnelQueuePerDaemon {
		return nil, ErrTunnelQueueFull
	}
	ch := make(chan TunnelResult, 1)
	s.tasks[task.ID] = ch
	s.taskDaemon[task.ID] = daemonID
	s.queues[daemonID] = append(s.queues[daemonID], task)
	return ch, nil
}

// CancelTask drops a queued task and its waiter — called when the relay
// side gives up (timeout/disconnect) so a stale request can't execute
// later against a reconnected daemon.
func (s *Store) CancelTask(taskID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tasks, taskID)
	delete(s.taskDaemon, taskID)
	for daemonID, q := range s.queues {
		for i, t := range q {
			if t.ID == taskID {
				s.queues[daemonID] = append(q[:i], q[i+1:]...)
				break
			}
		}
	}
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

// Resolve delivers a daemon's response to the waiting relay. The task
// must belong to the responding daemon — otherwise any linked daemon that
// learns a task ID could inject a forged result into another org's relay.
func (s *Store) Resolve(daemonID string, res TunnelResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taskDaemon[res.ID] != daemonID {
		return ErrNoTunnelTask
	}
	ch, ok := s.tasks[res.ID]
	if !ok {
		return ErrNoTunnelTask
	}
	delete(s.tasks, res.ID)
	delete(s.taskDaemon, res.ID)
	ch <- res
	return nil
}

// CancelWaiters drops all waiters and pending tasks for a daemon
// (link teardown) — queued tasks must not execute against a reconnected
// daemon as if the caller were still waiting.
func (s *Store) CancelWaiters(daemonID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.queues, daemonID)
	for taskID, d := range s.taskDaemon {
		if d == daemonID {
			delete(s.tasks, taskID)
			delete(s.taskDaemon, taskID)
		}
	}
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
