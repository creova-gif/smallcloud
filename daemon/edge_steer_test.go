package daemon

import (
	"context"
	"strings"
	"testing"
)

// seedRoutedPrimary installs the minimum a demotion needs: route +
// meta for acme/web (mirrors TestApplyReplicaDemotionStopsWriter's
// fixture minus the litestream child — steering doesn't touch it).
func seedRoutedPrimary(t *testing.T, d *Daemon) {
	t.Helper()
	d.router.SwapRoute("acme", "web", "web.acme.test", "rel-1", "127.0.0.1:18001")
	d.metaMu.Lock()
	d.appMeta[tenantKey("acme", "web")] = AppMeta{
		OrgID: "acme", AppName: "web", ReadReplicas: true,
		ReplicaURL: "s3://bk/acme/web", SQLitePath: "/data/app.db",
		SyncMs: 1000, Domain: "web.acme.test",
	}
	d.metaMu.Unlock()
}

func TestDemotionWithSteerKeepsProxyRoute(t *testing.T) {
	d, _, rt := promoteTestDaemon(t)
	seedRoutedPrimary(t, d)

	d.applyReplicaDemotion(context.Background(), cpReplicaDemotion{
		Org: "acme", App: "web", FenceToken: "fence_s",
		SteerAddr: "http://127.0.0.1:19000",
	})

	// Route survives as a steering proxy — the domain keeps serving.
	route, ok := d.router.GetRoute("acme", "web")
	if !ok {
		t.Fatal("steered route deleted")
	}
	if route.SteerUpstream != "http://127.0.0.1:19000" {
		t.Fatalf("steer upstream: %+v", route)
	}
	caddy := RenderCaddyfile(route, "/healthz")
	if !strings.Contains(caddy, "reverse_proxy http://127.0.0.1:19000") {
		t.Fatalf("caddyfile missing steer proxy:\n%s", caddy)
	}
	if strings.Contains(caddy, "reverse_proxy 127.0.0.1:18001") {
		t.Fatal("caddyfile still proxies to dead local upstream")
	}

	// Writer containers still stopped — steering is traffic-plane only.
	rt.mu.Lock()
	stopped := len(rt.stopped) > 0
	rt.mu.Unlock()
	if !stopped {
		t.Fatal("release container not stopped on steered demotion")
	}

	d.metaMu.RLock()
	m := d.appMeta[tenantKey("acme", "web")]
	d.metaMu.RUnlock()
	if !m.Demoted {
		t.Fatalf("meta not demoted: %+v", m)
	}
	// Status reports the steered route honestly.
	st, err := d.Status("acme", "web")
	if err != nil || st.Route.SteerUpstream != "http://127.0.0.1:19000" {
		t.Fatalf("status route: %+v err=%v", st.Route, err)
	}
	if !auditHas(d, "edge_demoted") {
		t.Fatal("missing edge_demoted audit")
	}
}

func TestDemotionInvalidSteerDeletesRoute(t *testing.T) {
	d, _, _ := promoteTestDaemon(t)
	seedRoutedPrimary(t, d)

	for _, bad := range []string{
		"javascript:alert(1)", "ftp://evil.example/x", "http://",
		"https://user:pass@example.com/", "http://ok host/", "//host/path",
	} {
		seedRoutedPrimary(t, d) // restore route between cases
		d.applyReplicaDemotion(context.Background(), cpReplicaDemotion{
			Org: "acme", App: "web", FenceToken: "f", SteerAddr: bad,
		})
		if _, ok := d.router.GetRoute("acme", "web"); ok {
			t.Fatalf("invalid steer %q kept route", bad)
		}
		// Reset for next iteration.
		d.metaMu.Lock()
		delete(d.appMeta, tenantKey("acme", "web"))
		d.metaMu.Unlock()
	}
}

func TestApplyReplicaSteer(t *testing.T) {
	d, _, _ := promoteTestDaemon(t)
	seedRoutedPrimary(t, d)
	d.metaMu.Lock()
	m := d.appMeta[tenantKey("acme", "web")]
	m.Demoted = true
	d.appMeta[tenantKey("acme", "web")] = m
	d.metaMu.Unlock()

	// Non-demoted metas never steer.
	d.metaMu.Lock()
	d.appMeta[tenantKey("acme", "live")] = AppMeta{OrgID: "acme", AppName: "live"}
	d.metaMu.Unlock()
	d.applyReplicaSteer(cpSteer{Org: "acme", App: "live", SteerAddr: "http://127.0.0.1:1"})
	if _, ok := d.router.GetRoute("acme", "live"); ok {
		t.Fatal("steer applied to non-demoted app")
	}

	// Invalid addr rejected before touching the route table.
	d.applyReplicaSteer(cpSteer{Org: "acme", App: "web", SteerAddr: "gopher://x"})
	if route, _ := d.router.GetRoute("acme", "web"); route.SteerUpstream != "" {
		t.Fatal("invalid steer applied")
	}

	// Valid steer installs the proxy and audits once.
	d.applyReplicaSteer(cpSteer{Org: "acme", App: "web", SteerAddr: "http://127.0.0.1:19000"})
	route, _ := d.router.GetRoute("acme", "web")
	if route.SteerUpstream != "http://127.0.0.1:19000" {
		t.Fatalf("steer not applied: %+v", route)
	}
	if !auditHas(d, "edge_route_steered") {
		t.Fatal("missing edge_route_steered audit")
	}
	// Idempotent: same addr on the next poll doesn't re-audit.
	before := len(d.audit.Snapshot())
	d.applyReplicaSteer(cpSteer{Org: "acme", App: "web", SteerAddr: "http://127.0.0.1:19000"})
	if got := len(d.audit.Snapshot()); got != before {
		t.Fatalf("unchanged steer re-audited: %d → %d", before, got)
	}

	// A changed addr updates the proxy (promoted node moved ports).
	d.applyReplicaSteer(cpSteer{Org: "acme", App: "web", SteerAddr: "http://127.0.0.1:19001"})
	route, _ = d.router.GetRoute("acme", "web")
	if route.SteerUpstream != "http://127.0.0.1:19001" {
		t.Fatalf("steer update failed: %+v", route)
	}
}

func TestApplyReplicaSteerNoRouteAuditsFailure(t *testing.T) {
	d, _, _ := promoteTestDaemon(t)
	d.metaMu.Lock()
	// Demoted meta without a domain can't rebuild a route — the steer
	// fails honestly instead of inventing one.
	d.appMeta[tenantKey("acme", "web")] = AppMeta{OrgID: "acme", AppName: "web", Demoted: true}
	d.metaMu.Unlock()

	d.applyReplicaSteer(cpSteer{Org: "acme", App: "web", SteerAddr: "http://127.0.0.1:19000"})
	if !auditHas(d, "edge_steer_failed") {
		t.Fatal("missing edge_steer_failed audit for route-less steer")
	}
}

// A demotion that landed before the steer target was known deletes
// the route; the steers-poll backstop must resurrect it from the
// meta's domain or the domain stays dark forever.
func TestApplyReplicaSteerResurrectsDeletedRoute(t *testing.T) {
	d, _, _ := promoteTestDaemon(t)
	seedRoutedPrimary(t, d)
	d.router.DeleteRoute("acme", "web")
	d.metaMu.Lock()
	m := d.appMeta[tenantKey("acme", "web")]
	m.Demoted = true
	d.appMeta[tenantKey("acme", "web")] = m
	d.metaMu.Unlock()

	d.applyReplicaSteer(cpSteer{Org: "acme", App: "web", SteerAddr: "http://127.0.0.1:19000"})
	route, ok := d.router.GetRoute("acme", "web")
	if !ok {
		t.Fatal("steer did not resurrect the deleted route")
	}
	if route.Domain != "web.acme.test" || route.SteerUpstream != "http://127.0.0.1:19000" {
		t.Fatalf("resurrected route: %+v", route)
	}
	if !auditHas(d, "edge_route_steered") {
		t.Fatal("missing edge_route_steered audit")
	}
}

// A repeated demotion carrying a steer addr must still apply it —
// the fast tunnel demote usually lands before CP knows the promoted
// writer's address, so the steer only arrives on a later directive.
func TestDemotionRepeatAppliesLateSteer(t *testing.T) {
	d, _, _ := promoteTestDaemon(t)
	seedRoutedPrimary(t, d)

	d.applyReplicaDemotion(context.Background(), cpReplicaDemotion{
		Org: "acme", App: "web", FenceToken: "fence_s",
	})
	if _, ok := d.router.GetRoute("acme", "web"); ok {
		t.Fatal("route survived steerless demotion")
	}

	// Second demote (poll or tunnel retry) now carries the steer.
	d.applyReplicaDemotion(context.Background(), cpReplicaDemotion{
		Org: "acme", App: "web", FenceToken: "fence_s",
		SteerAddr: "http://127.0.0.1:19000",
	})
	route, ok := d.router.GetRoute("acme", "web")
	if !ok || route.SteerUpstream != "http://127.0.0.1:19000" {
		t.Fatalf("late steer not applied: %+v", route)
	}
}

// After failback a former demoted node can hold a steered route as a
// shadow — the poll keeps it pointed at the current writer instead of
// letting it go stale.
func TestApplyReplicaSteerRefreshesPostFailbackRoute(t *testing.T) {
	d, _, _ := promoteTestDaemon(t)
	seedRoutedPrimary(t, d)
	d.metaMu.Lock()
	m := d.appMeta[tenantKey("acme", "web")]
	m.Demoted = true
	d.appMeta[tenantKey("acme", "web")] = m
	d.metaMu.Unlock()
	d.router.SteerRoute("acme", "web", "http://127.0.0.1:19000")

	// Failback: meta is now a shadow, route still steered.
	d.metaMu.Lock()
	m = d.appMeta[tenantKey("acme", "web")]
	m.Demoted, m.Shadow = false, true
	d.appMeta[tenantKey("acme", "web")] = m
	d.metaMu.Unlock()

	d.applyReplicaSteer(cpSteer{Org: "acme", App: "web", SteerAddr: "http://127.0.0.1:19001"})
	route, _ := d.router.GetRoute("acme", "web")
	if route.SteerUpstream != "http://127.0.0.1:19001" {
		t.Fatalf("post-failback steer not refreshed: %+v", route)
	}
}

func TestValidSteerAddr(t *testing.T) {
	valid := []string{
		"http://127.0.0.1:18000",
		"https://edge.example.com",
		"https://edge.example.com:8443",
		"http://[::1]:8080",
	}
	for _, s := range valid {
		if !validSteerAddr(s) {
			t.Fatalf("valid addr rejected: %q", s)
		}
	}
	invalid := []string{
		"", "javascript:alert(1)", "ftp://x", "file:///etc/passwd",
		"https://user:pw@example.com/", "http://host/path#frag", "http://a b/",
		"//host/path", "http://", string(make([]byte, 400)),
	}
	for _, s := range invalid {
		if validSteerAddr(s) {
			t.Fatalf("invalid addr accepted: %q", s)
		}
	}
}

func TestSteerAddrFor(t *testing.T) {
	d, _, _ := promoteTestDaemon(t)

	// No public host → loopback upstream (same-host/LAN staging).
	if got := d.steerAddrFor("127.0.0.1:18999"); got != "http://127.0.0.1:18999" {
		t.Fatalf("loopback steer: %q", got)
	}
	if got := d.steerAddrFor(""); got != "" {
		t.Fatalf("empty upstream steer: %q", got)
	}

	// Public host set → the node's own edge, scheme normalized to https.
	t.Setenv("SMALLCLOUD_PUBLIC_HOST", "edge.example.com")
	if got := d.steerAddrFor("127.0.0.1:18999"); got != "https://edge.example.com" {
		t.Fatalf("public steer: %q", got)
	}
	t.Setenv("SMALLCLOUD_PUBLIC_HOST", "http://edge.test:8080")
	if got := d.steerAddrFor("127.0.0.1:18999"); got != "http://edge.test:8080" {
		t.Fatalf("scheme-preserving steer: %q", got)
	}
}

func TestReconcileContainersSkipsDemotedRoute(t *testing.T) {
	d, _, rt := promoteTestDaemon(t)
	seedRoutedPrimary(t, d)
	d.metaMu.Lock()
	m := d.appMeta[tenantKey("acme", "web")]
	m.Demoted = true
	d.appMeta[tenantKey("acme", "web")] = m
	d.metaMu.Unlock()
	// Force the container to look dead — without the demoted skip,
	// reconcile would resurrect the fenced writer.
	rt.dead = true

	d.ReconcileContainers(context.Background())

	rt.mu.Lock()
	defer rt.mu.Unlock()
	for _, s := range rt.started {
		if s.AppName == "web" {
			t.Fatalf("demoted app container resurrected: %+v", s)
		}
	}
}

func TestPromoteAdvertisesSteerAddr(t *testing.T) {
	d, dir, _ := promoteTestDaemon(t)
	key, _ := seedShadow(t, d, dir)

	d.applyReplicaAssignment(context.Background(), cpReplicaAssignment{
		Org: "acme", App: "web", Repo: "acme/web",
		SHA: "abc1234deadbeef", State: "fenced", FenceToken: "fence_steer",
	})

	d.metaMu.RLock()
	m := d.appMeta[key]
	d.metaMu.RUnlock()
	// Stub runtime upstream is 127.0.0.1:18999 → loopback steer addr.
	if m.SteerAddr != "http://127.0.0.1:18999" {
		t.Fatalf("meta steer addr: %q", m.SteerAddr)
	}
	wants, _, _ := d.replicaWantsSnapshot()
	if len(wants) != 1 || wants[0].SteerAddr != "http://127.0.0.1:18999" {
		t.Fatalf("want steer addr: %+v", wants)
	}

	// Shadow status reports steer pre-promotion too — that's what CP
	// puts on the assignment before the fence lands.
	t.Setenv("SMALLCLOUD_EDGE_READS", "1")
	s := d.edgeReplicas()
	k2 := tenantKey("acme", "web2")
	s.mu.Lock()
	s.reps[k2] = &edgeReplica{
		key: k2, orgID: "acme", appName: "web2", state: "serving",
		upstream: "127.0.0.1:19002", port: 19002,
	}
	s.mu.Unlock()
	d.metaMu.Lock()
	d.appMeta[k2] = AppMeta{
		OrgID: "acme", AppName: "web2", Shadow: true, ReadReplicas: true,
	}
	d.metaMu.Unlock()
	_, statuses, _ := d.replicaWantsSnapshot()
	found := false
	for _, st := range statuses {
		if st.App == "web2" {
			found = true
			if st.SteerAddr != "http://127.0.0.1:19002" {
				t.Fatalf("shadow steer addr: %q", st.SteerAddr)
			}
		}
	}
	if !found {
		t.Fatal("shadow status missing")
	}
}
