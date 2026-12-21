package daemon

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"sync"
	"time"
)

// ReplicaSpec is everything the supervisor needs to run one app's
// replication process (EXP-E). Paths are host-resolved — the container's
// /data/... mount maps through resolveHostSQLitePath.
type ReplicaSpec struct {
	DBPath     string `json:"db_path"`
	ReplicaURL string `json:"replica_url"`
	SyncMs     int    `json:"sync_ms"`
	// Managed-bucket creds (CP-2) — written into the replica's yml, not
	// the daemon env, so per-org credentials stay scoped to the app.
	AccessKey string `json:"-"`
	SecretKey string `json:"-"`
}

// ReplicaStatus is the declared health state surfaced on AppStatus —
// missing_binary and no_replica are honest states, not failures.
type ReplicaStatus struct {
	State      string `json:"state"` // running|stopped|missing_binary|no_replica|backoff
	Restarts   int    `json:"restarts"`
	ReplicaURL string `json:"replica_url,omitempty"`
	LastError  string `json:"last_error,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
}

// DrillReceipt is the measured RPO proof a failover drill emits (audited
// litestream_drill). rpo_bound_ms is the worst-case data-loss window the
// drill observed — the number the "<1s RPO" claim must stand behind.
type DrillReceipt struct {
	OrgID           string `json:"org_id"`
	AppName         string `json:"app_name"`
	DrillAt         string `json:"drill_at"`
	StoppedAt       string `json:"stopped_at"`
	RestoredRunning bool   `json:"restored_running"`
	ReplicaLagMs    int64  `json:"replica_lag_ms"`
	RPOBoundMs      int64  `json:"rpo_bound_ms"`
	RestoreDir      string `json:"restore_dir,omitempty"`
	Detail          string `json:"detail,omitempty"`
}

var ErrNoReplica = errors.New("app has no replica configured")

// replicaProc tracks one supervised litestream child.
type replicaProc struct {
	spec       ReplicaSpec
	ymlPath    string
	cmd        *exec.Cmd
	cancel     context.CancelFunc
	state      string
	restarts   int
	lastErr    string
	startedAt  time.Time
	cleanSince time.Time
	stop       bool
}

// LitestreamSupervisor owns per-app litestream replicate children:
// spawn, bounded-backoff restart, stop, status (EXP-E).
type LitestreamSupervisor struct {
	mu       sync.Mutex
	procs    map[string]*replicaProc
	bin      string // resolved binary path; "" = not yet resolved
	noBin    bool   // resolution attempted, binary absent
	stateDir string
	audit    func(AuditEvent)
}

func NewLitestreamSupervisor(stateDir string, audit func(AuditEvent)) *LitestreamSupervisor {
	return &LitestreamSupervisor{procs: make(map[string]*replicaProc), stateDir: stateDir, audit: audit}
}

// SetBin forces the binary path (tests + SMALLCLOUD_LITESTREAM_BIN).
func (s *LitestreamSupervisor) SetBin(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bin = path
	s.noBin = false
}

func (s *LitestreamSupervisor) binary() string {
	if s.bin != "" {
		return s.bin
	}
	if env := strings.TrimSpace(os.Getenv("SMALLCLOUD_LITESTREAM_BIN")); env != "" {
		s.bin = env
		return s.bin
	}
	p, err := exec.LookPath("litestream")
	if err != nil {
		s.noBin = true
		return ""
	}
	s.bin = p
	return s.bin
}

// renderLitestreamYML emits the per-app replicate config. No lease
// stanza: litestream's config schema (through 0.5.x) has no lease
// field — distributed leasing exists only in the Go library API, so a
// `lease:` key is rejected as unrecognized. Replica fencing is the CP's
// job (ADR-014 fence token), not litestream's.
func renderLitestreamYML(spec ReplicaSpec) string {
	syncMs := spec.SyncMs
	if syncMs <= 0 {
		syncMs = 1000
	}
	yml := fmt.Sprintf("dbs:\n  - path: %s\n    replicas:\n      - url: %s\n        sync-interval: %dms\n",
		yamlScalar(spec.DBPath), yamlScalar(spec.ReplicaURL), syncMs)
	if spec.AccessKey != "" {
		yml += fmt.Sprintf("        access-key-id: %s\n        secret-access-key: %s\n",
			yamlScalar(spec.AccessKey), yamlScalar(spec.SecretKey))
	}
	return yml
}

// yamlScalar renders s as a single-quoted YAML scalar — tenant-controlled
// paths/URLs may contain spaces, '#', or quotes that would otherwise
// truncate or corrupt the generated config.
func yamlScalar(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// Start (re)launches replication for an app. Missing binary or empty
// ReplicaURL are declared states — never errors that block a deploy.
func (s *LitestreamSupervisor) Start(key string, spec ReplicaSpec) ReplicaStatus {
	s.mu.Lock()
	if p, ok := s.procs[key]; ok {
		// Idempotent only when already running AND the spec is unchanged —
		// a spec drift (new replica_url/creds/db path) must restart the
		// child or it keeps replicating to the stale target.
		if p.state == "running" && p.spec == spec {
			st := statusOf(p)
			s.mu.Unlock()
			return st
		}
		// Any other state (backoff included) must not keep its child:
		// installing a new proc without stopping the old one leaves two
		// replicate writers on the same DB. Stop outside the lock — the
		// orphaned watcher exits on its own within its backoff window.
		p.stop = true
		cancel := p.cancel
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		s.mu.Lock()
	}
	if spec.ReplicaURL == "" {
		s.procs[key] = &replicaProc{spec: spec, state: "no_replica"}
		s.mu.Unlock()
		return ReplicaStatus{State: "no_replica"}
	}
	bin := s.binary()
	if bin == "" {
		s.procs[key] = &replicaProc{spec: spec, state: "missing_binary", lastErr: "litestream binary not found"}
		s.mu.Unlock()
		return ReplicaStatus{State: "missing_binary", LastError: "litestream binary not found"}
	}
	if spec.DBPath == "" {
		s.procs[key] = &replicaProc{spec: spec, state: "stopped", lastErr: "no sqlite path"}
		s.mu.Unlock()
		return ReplicaStatus{State: "stopped", LastError: "no sqlite path"}
	}

	ymlPath := filepath.Join(s.stateDir, "litestream", key+".yml")
	if err := os.MkdirAll(filepath.Dir(ymlPath), 0o755); err != nil {
		s.mu.Unlock()
		return ReplicaStatus{State: "stopped", LastError: err.Error()}
	}
	if err := os.WriteFile(ymlPath, []byte(renderLitestreamYML(spec)), 0o600); err != nil {
		s.mu.Unlock()
		return ReplicaStatus{State: "stopped", LastError: err.Error()}
	}

	p := &replicaProc{spec: spec, ymlPath: ymlPath}
	s.procs[key] = p
	s.mu.Unlock()
	s.spawn(key, p, bin)
	s.mu.Lock()
	st := statusOf(p)
	s.mu.Unlock()
	return st
}

// spawn launches the child and installs the exit watcher with bounded
// backoff: 250ms doubling to 30s, reset after a 60s clean run.
func (s *LitestreamSupervisor) spawn(key string, p *replicaProc, bin string) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, "replicate", "-config", p.ymlPath)
	p.cmd = cmd
	p.cancel = cancel
	p.startedAt = time.Now().UTC()
	p.cleanSince = p.startedAt
	p.state = "running"
	_ = cmd.Start()

	go func() {
		backoff := 250 * time.Millisecond
		for {
			err := cmd.Wait()
			s.mu.Lock()
			if p.stop {
				p.state = "stopped"
				if err != nil {
					p.lastErr = err.Error()
				}
				s.mu.Unlock()
				return
			}
			p.restarts++
			p.state = "backoff"
			p.lastErr = fmt.Sprintf("exited: %v", err)
			if time.Since(p.cleanSince) > 60*time.Second {
				backoff = 250 * time.Millisecond
			}
			wait := backoff
			s.mu.Unlock()

			if p.restarts == 1 && s.audit != nil {
				orgID, appName := splitTenantKey(key)
				s.audit(AuditEvent{Type: "litestream_restart", OrgID: orgID, AppName: appName,
					Detail: fmt.Sprintf("restart=%d err=%v", p.restarts, err)})
			}

			time.Sleep(wait)
			if backoff < 30*time.Second {
				backoff *= 2
			}

			s.mu.Lock()
			if p.stop {
				p.state = "stopped"
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			ctx, cancel := context.WithCancel(context.Background())
			cmd = exec.CommandContext(ctx, bin, "replicate", "-config", p.ymlPath)
			s.mu.Lock()
			p.cmd = cmd
			p.cancel = cancel
			p.startedAt = time.Now().UTC()
			p.cleanSince = p.startedAt
			p.state = "running"
			s.mu.Unlock()
			_ = cmd.Start()
		}
	}()
}

// Stop halts the app's replication child without removing status.
func (s *LitestreamSupervisor) Stop(key string) {
	s.mu.Lock()
	p, ok := s.procs[key]
	if !ok {
		s.mu.Unlock()
		return
	}
	p.stop = true
	s.mu.Unlock()
	if p.cancel != nil {
		p.cancel()
	}
}

// Remove stops and forgets the app entirely (DeleteApp). The rendered
// config can embed replica credentials, so it is deleted with the app
// rather than left on disk.
func (s *LitestreamSupervisor) Remove(key string) {
	s.Stop(key)
	s.mu.Lock()
	p, ok := s.procs[key]
	delete(s.procs, key)
	s.mu.Unlock()
	ymlPath := ""
	if ok && p != nil {
		ymlPath = p.ymlPath
	}
	if ymlPath == "" {
		ymlPath = filepath.Join(s.stateDir, "litestream", key+".yml")
	}
	_ = os.Remove(ymlPath)
}

// Status reports the declared state; absent = never configured.
func (s *LitestreamSupervisor) Status(key string) *ReplicaStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.procs[key]
	if !ok {
		return nil
	}
	st := statusOf(p)
	return &st
}

func statusOf(p *replicaProc) ReplicaStatus {
	st := ReplicaStatus{State: p.state, Restarts: p.restarts, ReplicaURL: p.spec.ReplicaURL,
		LastError: p.lastErr}
	if !p.startedAt.IsZero() {
		st.StartedAt = p.startedAt.Format(time.RFC3339)
	}
	return st
}

// Shutdown stops all children (daemon stop path).
func (s *LitestreamSupervisor) Shutdown() {
	s.mu.Lock()
	keys := make([]string, 0, len(s.procs))
	for k, p := range s.procs {
		p.stop = true
		keys = append(keys, k)
	}
	s.mu.Unlock()
	for _, k := range keys {
		s.mu.Lock()
		p := s.procs[k]
		s.mu.Unlock()
		if p != nil && p.cancel != nil {
			p.cancel()
		}
	}
}
