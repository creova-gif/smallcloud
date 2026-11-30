package daemon

import "testing"

func TestContainerEnvEgressInjection(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	rt := &stubContainerRuntime{}
	d.SetRuntime(rt)

	cfg := sampleConfig()
	cfg.Env = map[string]string{
		"API_KEY":                 "user-secret",
		"SMALLCLOUD_EGRESS_TOKEN": "user-override",
	}
	d.SetEgress("http://edgegate.internal:8080", "eg-token")

	if _, err := d.Deploy(cfg, "v1.0.0"); err != nil {
		t.Fatalf("deploy failed: %v", err)
	}
	if len(rt.started) != 1 {
		t.Fatalf("expected 1 Start call, got %d", len(rt.started))
	}
	env := rt.started[0].Env

	want := map[string]string{
		"SMALLCLOUD_EGRESS_URL":         "http://edgegate.internal:8080",
		"SMALLCLOUD_EGRESS_TOKEN":       "user-override", // user key wins — per-app opt-out
		"SMALLCLOUD_EGRESS_AUTH_HEADER": "X-EdgeGate-Token",
		"SMALLCLOUD_EGRESS_ORG":         cfg.App.OrgID,
		"SMALLCLOUD_EGRESS_WORKLOAD":    cfg.App.Name,
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("env[%s] = %q, want %q", k, env[k], v)
		}
	}
	if env["API_KEY"] != "user-secret" {
		t.Errorf("user env lost: %q", env["API_KEY"])
	}

	// Egress wiring is runtime-only: daemon-injected vars must not be
	// persisted into AppMeta.Env (state.json). The user's own
	// SMALLCLOUD_EGRESS_TOKEN override is theirs and stays.
	d.metaMu.RLock()
	meta := d.appMeta[tenantKey(cfg.App.OrgID, cfg.App.Name)]
	d.metaMu.RUnlock()
	if meta.Env["SMALLCLOUD_EGRESS_URL"] != "" {
		t.Errorf("SMALLCLOUD_EGRESS_URL persisted: %q", meta.Env["SMALLCLOUD_EGRESS_URL"])
	}
	if meta.Env["SMALLCLOUD_EGRESS_ORG"] != "" {
		t.Errorf("SMALLCLOUD_EGRESS_ORG persisted: %q", meta.Env["SMALLCLOUD_EGRESS_ORG"])
	}
	if meta.Env["SMALLCLOUD_EGRESS_AUTH_HEADER"] != "" {
		t.Errorf("SMALLCLOUD_EGRESS_AUTH_HEADER persisted: %q", meta.Env["SMALLCLOUD_EGRESS_AUTH_HEADER"])
	}
}

func TestContainerEnvEgressDisabledPassthrough(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	env := map[string]string{"A": "1"}
	got := d.containerEnv("org", "app", env)
	if len(got) != 1 || got["A"] != "1" {
		t.Fatalf("expected passthrough, got %v", got)
	}
	if len(env) != 1 {
		t.Fatalf("input mutated: %v", env)
	}
}

func TestContainerEnvEgressDoesNotMutateInput(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetEgress("http://eg:8080", "tok")
	env := map[string]string{"A": "1"}
	got := d.containerEnv("o", "a", env)
	if _, ok := env["SMALLCLOUD_EGRESS_URL"]; ok {
		t.Fatal("input env mutated")
	}
	if got["SMALLCLOUD_EGRESS_URL"] != "http://eg:8080" {
		t.Fatalf("missing injected var: %v", got)
	}
}
