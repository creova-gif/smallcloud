package cp

import (
	"os"
	"strings"
	"testing"
)

// TestPostgresBackendRoundTrip exercises the real Postgres backend. It is
// env-gated: set SMALLCLOUD_CP_TEST_PG_DSN to a scratch database DSN
// (e.g. postgres://localhost:5432/smallcloud_cp_test?sslmode=disable).
// The backend creates cp_state if absent; point it at a throwaway DB.
func TestPostgresBackendRoundTrip(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("SMALLCLOUD_CP_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("SMALLCLOUD_CP_TEST_PG_DSN unset — Postgres integration test skipped")
	}

	b, err := openPostgresBackend(dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	s := newStoreWithBackend(b)

	acct, token := s.CreateAccount("pg@example.com")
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
	s.TrackBinding(reg.Daemon.ID, "acme/api", "add")
	s.RecordPlacement(Placement{OrgID: org.ID, AppName: "api", DaemonID: reg.Daemon.ID,
		Role: "byo", ReleaseID: "rel_1"})
	s.UpsertSubscription(org.ID, Subscription{OrgID: org.ID, Status: "active"})
	s.RecordMetering(org.ID, "api", "2026-12", 0.05)
	s.Close()

	// Reopen — every collection must survive.
	b2, err := openPostgresBackend(dsn)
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
}

// TestStoreFromEnvPostgresSpec verifies spec routing: a postgres:// DSN
// reaches the pgx backend (connection failure is expected without a
// server — what matters is it is NOT rejected as an unknown backend).
func TestStoreFromEnvPostgresSpec(t *testing.T) {
	t.Setenv("SMALLCLOUD_CP_STORE", "postgres://127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	_, err := NewStoreFromEnv("")
	if err == nil {
		t.Fatal("expected connect failure against unreachable postgres")
	}
	if strings.Contains(err.Error(), "unknown backend") {
		t.Fatalf("postgres spec rejected as unknown backend: %v", err)
	}
}
