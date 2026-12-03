package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeAccessLines(t *testing.T, dir, domain string, n int, size int64) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, domain+".access.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	defer f.Close()
	for i := 0; i < n; i++ {
		fmt.Fprintf(f, `{"size":%d,"request":{"host":%q,"method":"GET","uri":"/"}}`, size, domain)
		f.WriteString("\n")
	}
}

func testRoutes() []RouteEntry {
	return []RouteEntry{
		{OrgID: "org-alpha", AppName: "micro-crm", Domain: "crm.smallcloud.dev",
			ActiveReleaseID: "v1", ActiveUpstream: "127.0.0.1:9001"},
	}
}

func TestAccessLogCountsRequests(t *testing.T) {
	dir := t.TempDir()
	src := newAccessLogSource(dir)
	writeAccessLines(t, dir, "crm.smallcloud.dev", 3, 100)
	writeAccessLines(t, dir, "unknown.example.com", 5, 100)
	// Malformed + host-with-port lines.
	os.WriteFile(filepath.Join(dir, "crm.smallcloud.dev.access.log"),
		append(mustRead(t, filepath.Join(dir, "crm.smallcloud.dev.access.log")),
			[]byte("not json\n{\"size\":7,\"request\":{\"host\":\"CRM.SMALLCLOUD.DEV:443\"}}\n")...), 0o644)

	deltas := src.Sample(context.Background(), testRoutes())
	// First sight → history skipped (seek-to-end invariant).
	if len(deltas) != 0 {
		t.Fatalf("first sight must skip history: %+v", deltas)
	}

	writeAccessLines(t, dir, "crm.smallcloud.dev", 4, 50)
	deltas = src.Sample(context.Background(), testRoutes())
	if len(deltas) != 1 || deltas[0].Requests != 4 || deltas[0].BytesOut != 200 {
		t.Fatalf("deltas: %+v", deltas)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func writeAccessLinesStatus(t *testing.T, dir, domain string, lines []int) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, domain+".access.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	defer f.Close()
	for _, st := range lines {
		fmt.Fprintf(f, `{"size":10,"status":%d,"request":{"host":%q,"method":"GET","uri":"/"}}`, st, domain)
		f.WriteString("\n")
	}
}

func TestAccessLogCountsErrors(t *testing.T) {
	dir := t.TempDir()
	src := newAccessLogSource(dir)
	writeAccessLinesStatus(t, dir, "crm.smallcloud.dev", []int{200, 200, 500, 502, 404, 429, 0})
	_ = src.Sample(context.Background(), testRoutes()) // first sight → skip

	writeAccessLinesStatus(t, dir, "crm.smallcloud.dev", []int{200, 500, 503, 400})
	deltas := src.Sample(context.Background(), testRoutes())
	if len(deltas) != 1 {
		t.Fatalf("deltas: %+v", deltas)
	}
	if deltas[0].Requests != 4 || deltas[0].Errors != 2 {
		t.Fatalf("expected 4 reqs / 2 errs (5xx only), got %+v", deltas[0])
	}
}

func TestAccessLogTruncationResetsOffset(t *testing.T) {
	dir := t.TempDir()
	src := newAccessLogSource(dir)
	path := filepath.Join(dir, "crm.smallcloud.dev.access.log")
	writeAccessLines(t, dir, "crm.smallcloud.dev", 2, 10)
	_ = src.Sample(context.Background(), testRoutes()) // first sight
	writeAccessLines(t, dir, "crm.smallcloud.dev", 2, 10)
	_ = src.Sample(context.Background(), testRoutes()) // consume

	if err := os.Truncate(path, 0); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	writeAccessLines(t, dir, "crm.smallcloud.dev", 3, 10)
	deltas := src.Sample(context.Background(), testRoutes())
	if len(deltas) != 1 || deltas[0].Requests != 3 {
		t.Fatalf("post-truncate deltas: %+v", deltas)
	}
}

func TestAccessLogBoundedRead(t *testing.T) {
	dir := t.TempDir()
	src := newAccessLogSource(dir)
	src.maxRead = 300 // ~2 lines of our fixture shape
	writeAccessLines(t, dir, "crm.smallcloud.dev", 2, 10)
	_ = src.Sample(context.Background(), testRoutes()) // first sight
	writeAccessLines(t, dir, "crm.smallcloud.dev", 20, 10)
	deltas := src.Sample(context.Background(), testRoutes())
	if len(deltas) != 1 {
		t.Fatalf("deltas: %+v", deltas)
	}
	if deltas[0].Requests > 6 {
		t.Fatalf("read bound ignored: %d requests", deltas[0].Requests)
	}
}

func TestAccessLogMissingDirNotAnError(t *testing.T) {
	src := newAccessLogSource(filepath.Join(t.TempDir(), "nope"))
	if deltas := src.Sample(context.Background(), testRoutes()); len(deltas) != 0 {
		t.Fatalf("missing dir must yield empty deltas: %+v", deltas)
	}
}

func TestRenderCaddyfileAccessLogDirective(t *testing.T) {
	routes := testRoutes()
	withLog := renderRouteTable(routes, nil, "/var/log/caddy", "")
	if !strings.Contains(withLog, "output file /var/log/caddy/crm.smallcloud.dev.access.log") ||
		!strings.Contains(withLog, "format json") {
		t.Fatalf("missing log directive:\n%s", withLog)
	}
	without := renderRouteTable(routes, nil, "", "")
	if strings.Contains(without, "\tlog {") {
		t.Fatalf("log directive without dir:\n%s", without)
	}
	// Halted apps keep logging — a 402'd app's demand is real signal.
	routes[0].Halted = true
	halted := renderRouteTable(routes, nil, "/var/log/caddy", "")
	if !strings.Contains(halted, "output file /var/log/caddy/crm.smallcloud.dev.access.log") {
		t.Fatalf("halted block lost log:\n%s", halted)
	}
}

func TestMeterTickRequestSourceFeedsBreaker(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	d.SetRuntime(&stubContainerRuntime{upstream: "127.0.0.1:18001"})
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}

	logDir := t.TempDir()
	src := newAccessLogSource(logDir)
	d.accessLogSrc.Store(src)
	writeAccessLines(t, logDir, "crm.smallcloud.dev", 10, 100)
	_ = src.Sample(context.Background(), nil) // first sight skip
	writeAccessLines(t, logDir, "crm.smallcloud.dev", 500, 1000)

	cfg := DefaultMeteringConfig()
	cfg.FlushThreshold = 0 // flush immediately
	cfg.RateUSDPerHour = 0 // isolate request pricing
	cfg.RateUSDPerMReq = 1.0
	d.meterTick(cfg, time.Now().UTC())

	st, err := d.Status("org-alpha", "micro-crm")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if st.Usage == nil || st.Usage.Requests != 500 || st.Usage.BytesOut != 500_000 {
		t.Fatalf("usage: %+v", st.Usage)
	}
	// 500 reqs @ $1/M → $0.0005 recorded.
	if st.Budget.CurrentUSD <= 0 {
		t.Fatalf("request spend not recorded: %+v", st.Budget)
	}
}

func TestEnableRequestMeteringReapplies(t *testing.T) {
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	rt := &stubContainerRuntime{upstream: "127.0.0.1:18001"}
	d.SetRuntime(rt)
	if _, err := d.Deploy(sampleConfig(), "v1"); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	logDir := filepath.Join(t.TempDir(), "logs")
	if err := d.EnableRequestMetering(logDir); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if d.accessLogSrc.Load() == nil {
		t.Fatal("access log source not registered")
	}
	// Rendered table now carries the log directive for the deployed route.
	table := renderRouteTable([]RouteEntry{{
		OrgID: "org-alpha", AppName: "micro-crm", Domain: "crm.smallcloud.dev",
		ActiveReleaseID: "v1"}}, nil, logDir, "")
	if !strings.Contains(table, logDir+"/crm.smallcloud.dev.access.log") {
		t.Fatalf("reapply render missing log: %s", table)
	}
}
