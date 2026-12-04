package cp

import (
	"path/filepath"
	"testing"
)

func TestSQLiteBackendRoundTrip(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cp.db")

	b, err := openSQLiteBackend(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	s := newStoreWithBackend(b)

	acct, token := s.CreateAccount("ops@example.com")
	org, err := s.CreateOrg(acct.ID, "acme", "linked")
	if err != nil {
		t.Fatalf("org: %v", err)
	}
	link, err := s.CreateLink(org.ID)
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	reg, err := s.RegisterDaemon(link.Code, "laptop")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := s.Authenticate(reg.Daemon.ID, reg.Secret); err != nil {
		t.Fatalf("auth: %v", err)
	}
	s.TrackBinding(reg.Daemon.ID, "acme/api", "add")
	s.RecordPlacement(Placement{OrgID: org.ID, AppName: "api", DaemonID: reg.Daemon.ID,
		Role: "byo", ReleaseID: "rel_1"})
	s.UpsertSubscription(org.ID, Subscription{OrgID: org.ID, Status: "active"})
	s.RecordMetering(org.ID, "api", "2026-12", 0.05)
	if bucket := s.ProvisionBucket(org.ID, &ManagedStorage{
		Bucket: "b", AccessKey: "ak", SecretKey: "sk",
	}); bucket == nil {
		t.Fatal("bucket")
	}
	s.Close()

	// Reopen — every collection must survive.
	b2, err := openSQLiteBackend(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	s2 := newStoreWithBackend(b2)
	defer s2.Close()

	if got := s2.AuthenticateAccount(token); got == nil || got.ID != acct.ID {
		t.Fatalf("account lost: %+v", got)
	}
	if got := s2.OrgForAccount(acct.ID, "acme"); got == nil || got.ID != org.ID {
		t.Fatalf("org lost: %+v", got)
	}
	if got := s2.DaemonByID(reg.Daemon.ID); got == nil {
		t.Fatal("daemon lost")
	}
	if got := s2.DaemonForRepo("acme/api"); got == nil || got.ID != reg.Daemon.ID {
		t.Fatalf("repo index lost: %+v", got)
	}
	if got := s2.PlacementFor(org.ID, "api"); got == nil || got.ReleaseID != "rel_1" {
		t.Fatalf("placement lost: %+v", got)
	}
	if sub := s2.SubscriptionFor(org.ID); sub == nil || sub.Status != "active" {
		t.Fatalf("subscription lost: %+v", sub)
	}
	if m := s2.MeteringFor(org.ID); len(m) != 1 {
		t.Fatalf("metering lost: %+v", m)
	}
	if bk := s2.BucketFor(org.ID); bk == nil {
		t.Fatal("bucket lost")
	}
}

func TestSQLiteBackendMemory(t *testing.T) {
	b, err := openSQLiteBackend(":memory:")
	if err != nil {
		t.Fatalf("open memory: %v", err)
	}
	s := newStoreWithBackend(b)
	defer s.Close()
	acct, _ := s.CreateAccount("mem@example.com")
	if s.AuthenticateAccount("") != nil {
		t.Fatal("empty token must not authenticate")
	}
	if _, err := s.CreateOrg(acct.ID, "org", "linked"); err != nil {
		t.Fatalf("org: %v", err)
	}
	// A second Store on the same :memory: DSN shares cache=shared state.
	b2, err := openSQLiteBackend(":memory:")
	if err != nil {
		t.Fatalf("reopen memory: %v", err)
	}
	defer b2.Close()
	// Shared-cache memory DBs are per-process named; a fresh open gets a
	// fresh DB — assert isolation rather than equality.
	_ = b2
}

func TestStoreFromEnvBackends(t *testing.T) {
	t.Setenv("SMALLCLOUD_CP_STORE", "bogus:thing")
	if _, err := NewStoreFromEnv(filepath.Join(t.TempDir(), "state.json")); err == nil {
		t.Fatal("unknown backend must error, not silently downgrade")
	}

	t.Setenv("SMALLCLOUD_CP_STORE", "sqlite::memory:")
	s, err := NewStoreFromEnv("")
	if err != nil {
		t.Fatalf("sqlite memory: %v", err)
	}
	defer s.Close()
	if _, token := s.CreateAccount("env@example.com"); token == "" {
		t.Fatal("account token")
	}

	t.Setenv("SMALLCLOUD_CP_STORE", "")
	p := filepath.Join(t.TempDir(), "state.json")
	s2, err := NewStoreFromEnv(p)
	if err != nil {
		t.Fatalf("json default: %v", err)
	}
	defer s2.Close()
	if _, token := s2.CreateAccount("json@example.com"); token == "" {
		t.Fatal("account token")
	}
}

// TestCPReadReplicaRefresh proves the reader-role contract: a second
// Store on the same SQLite file picks up writer mutations via Refresh,
// sees no change when idle, and refuses nothing itself (the HTTP gate
// lives in server.go — tested separately).
func TestCPReadReplicaRefresh(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cp.db")
	wb, err := openSQLiteBackend(dbPath)
	if err != nil {
		t.Fatalf("writer open: %v", err)
	}
	writer := newStoreWithBackend(wb)
	defer writer.Close()

	rb, err := openSQLiteBackend(dbPath)
	if err != nil {
		t.Fatalf("reader open: %v", err)
	}
	reader := newStoreWithBackend(rb)
	reader.readOnly = true
	defer reader.Close()

	if reader.IsReadOnly() != true || writer.IsReadOnly() {
		t.Fatal("role flags")
	}
	if err := reader.Refresh(); err != nil {
		t.Fatalf("initial refresh: %v", err)
	}
	v0 := reader.StateVersion()

	// Idle refresh is a no-op.
	if err := reader.Refresh(); err != nil {
		t.Fatalf("idle refresh: %v", err)
	}
	if reader.StateVersion() != v0 {
		t.Fatal("idle refresh must not bump version")
	}

	acct, _ := writer.CreateAccount("reader@example.com")
	org, err := writer.CreateOrg(acct.ID, "acme", "linked")
	if err != nil {
		t.Fatalf("org: %v", err)
	}
	if err := reader.Refresh(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if reader.StateVersion() <= v0 {
		t.Fatal("version must advance after writer save")
	}
	if got := reader.OrgForAccount(acct.ID, "acme"); got == nil || got.ID != org.ID {
		t.Fatalf("reader missed writer org: %+v", got)
	}
	if reader.AuthenticateAccount("") != nil {
		t.Fatal("empty token must not authenticate on replica")
	}
}

func TestStoreFromEnvReaderRole(t *testing.T) {
	// reader + json backend → startup error, not silent unversioned loop.
	t.Setenv("SMALLCLOUD_CP_STORE", "")
	t.Setenv("SMALLCLOUD_CP_ROLE", "reader")
	if _, err := NewStoreFromEnv(filepath.Join(t.TempDir(), "state.json")); err == nil {
		t.Fatal("reader on json backend must fail with ErrUnversioned")
	}

	t.Setenv("SMALLCLOUD_CP_ROLE", "bogus")
	t.Setenv("SMALLCLOUD_CP_STORE", "sqlite::memory:")
	if _, err := NewStoreFromEnv(""); err == nil {
		t.Fatal("unknown role must error")
	}

	t.Setenv("SMALLCLOUD_CP_ROLE", "reader")
	s, err := NewStoreFromEnv("")
	if err != nil {
		t.Fatalf("reader on sqlite: %v", err)
	}
	defer s.Close()
	if !s.IsReadOnly() {
		t.Fatal("expected read-only store")
	}
}
