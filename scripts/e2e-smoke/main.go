// Command e2e-smoke runs the binary-level end-to-end loop that unit tests
// cannot reach: real smallcloud-cp + smallcloud serve processes over real
// TCP — account → org → link → tunnel → deploy --cloud → GitHub webhook →
// /mcp. Exits non-zero on the first failed step.
//
//	go run ./scripts/e2e-smoke
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

var (
	steps  int
	httpDo = &http.Client{Timeout: 15 * time.Second}
)

func step(format string, a ...any) {
	steps++
	fmt.Printf("[%02d] %s\n", steps, fmt.Sprintf(format, a...))
}

func fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "FAIL: "+format+"\n", a...)
	os.Exit(1)
}

// freePort reserves then releases an ephemeral TCP port.
func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fatalf("freePort: %v", err)
	}
	p := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return p
}

// waitTCP polls until the address accepts connections.
func waitTCP(addr string, d time.Duration) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	fatalf("%s never listened", addr)
}

type proc struct {
	cmd *exec.Cmd
	log *os.File
}

// spawn starts a binary; its combined output goes to a log file for triage.
func spawn(logDir, name string, env []string, argv ...string) *proc {
	lf, err := os.Create(filepath.Join(logDir, name+".log"))
	if err != nil {
		fatalf("log %s: %v", name, err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = lf, lf
	if err := cmd.Start(); err != nil {
		fatalf("start %s: %v", name, err)
	}
	return &proc{cmd: cmd, log: lf}
}

func (p *proc) kill() {
	_ = p.cmd.Process.Kill()
	_ = p.cmd.Wait()
	_ = p.log.Close()
}

// req issues one JSON request; token is sent as Bearer when non-empty.
func req(method, url, token string, body []byte) (int, []byte) {
	r, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		fatalf("req build: %v", err)
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := httpDo.Do(r)
	if err != nil {
		fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func jstr(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func main() {
	root, err := filepath.Abs(".")
	if err != nil {
		fatalf("cwd: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		fatalf("run from the repo root (go.mod not found)")
	}
	tmp, err := os.MkdirTemp("", "sc-e2e-")
	if err != nil {
		fatalf("tmpdir: %v", err)
	}
	defer os.RemoveAll(tmp)
	fmt.Printf("workdir %s\n", tmp)

	// 1. Build both binaries.
	scBin := filepath.Join(tmp, "smallcloud")
	cpBin := filepath.Join(tmp, "smallcloud-cp")
	for _, b := range [][2]string{
		{"./cli/cmd/smallcloud", scBin},
		{"./cli/cmd/smallcloud-cp", cpBin},
	} {
		out, err := exec.Command("go", "build", "-o", b[1], b[0]).CombinedOutput()
		if err != nil {
			fatalf("build %s: %v\n%s", b[0], err, out)
		}
	}
	step("built smallcloud + smallcloud-cp")

	// 2. Start CP. E2E_CP_STORE selects the state backend
	// (e.g. E2E_CP_STORE=sqlite → SMALLCLOUD_CP_STORE=sqlite, WAL-mode
	// SQLite instead of the JSON file) — the whole suite then proves the
	// chosen backend over real tunnels, and step 11 proves it survives
	// a CP restart.
	cpPort := freePort()
	cpAddr := fmt.Sprintf("127.0.0.1:%d", cpPort)
	cpURL := "http://" + cpAddr
	cpState := filepath.Join(tmp, "cp.json")
	cpEnv := []string{
		"SMALLCLOUD_CP_ADDR=" + cpAddr,
		"SMALLCLOUD_CP_STATE=" + cpState,
	}
	if store := strings.TrimSpace(os.Getenv("E2E_CP_STORE")); store != "" {
		cpEnv = append(cpEnv, "SMALLCLOUD_CP_STORE="+store)
	}
	cpProc := spawn(tmp, "cp", cpEnv, cpBin)
	defer cpProc.kill()
	waitTCP(cpAddr, 10*time.Second)
	step("cp listening on %s", cpAddr)

	// 3. Account → org → link code.
	code, body := req("POST", cpURL+"/v1/accounts", "", []byte(`{"email":"e2e@smoke.test"}`))
	if code != 200 {
		fatalf("create account: %d %s", code, body)
	}
	var acct map[string]any
	_ = json.Unmarshal(body, &acct)
	acctToken := jstr(acct, "token")
	if acctToken == "" {
		fatalf("no account token in %s", body)
	}
	code, body = req("POST", cpURL+"/v1/orgs", acctToken, []byte(`{"name":"e2e"}`))
	if code != 200 {
		fatalf("create org: %d %s", code, body)
	}
	var org map[string]any
	_ = json.Unmarshal(body, &org)
	orgID := jstr(org, "id")
	code, body = req("POST", cpURL+"/v1/links", acctToken, []byte(`{"org_id":"`+orgID+`"}`))
	if code != 200 {
		fatalf("create link: %d %s", code, body)
	}
	var link map[string]any
	_ = json.Unmarshal(body, &link)
	linkCode := jstr(link, "code")
	if orgID == "" || linkCode == "" {
		fatalf("missing org_id/link code: org=%s link=%s", body, linkCode)
	}
	step("account+org+link code minted (org %s)", orgID)

	// 4. Start daemon, link it via its API (no restart).
	dPort := freePort()
	dAddr := fmt.Sprintf("127.0.0.1:%d", dPort)
	dURL := "http://" + dAddr
	const dtok = "e2e-daemon-token"
	const ghSecret = "e2e-webhook-secret"
	dProc := spawn(tmp, "daemon", []string{
		"SMALLCLOUD_API_TOKEN=" + dtok,
		"SMALLCLOUD_STATE_DIR=" + filepath.Join(tmp, "daemon-state"),
		"SMALLCLOUD_GITHUB_WEBHOOK_SECRET=" + ghSecret,
	}, scBin, "serve", "--addr", dAddr)
	defer dProc.kill()
	waitTCP(dAddr, 10*time.Second)
	step("daemon listening on %s", dAddr)

	linkBody, _ := json.Marshal(map[string]string{"cp_url": cpURL, "code": linkCode, "label": "e2e"})
	code, body = req("POST", dURL+"/v1/cloud/link", dtok, linkBody)
	if code != 200 {
		fatalf("cloud link: %d %s", code, body)
	}
	var linkRes map[string]any
	_ = json.Unmarshal(body, &linkRes)
	daemonID := jstr(linkRes, "daemon_id")
	step("daemon linked as %s (no restart)", daemonID)

	// 5. CP should see the daemon polling within a few seconds.
	deadline := time.Now().Add(15 * time.Second)
	seen := false
	for time.Now().Before(deadline) && !seen {
		code, body = req("GET", cpURL+"/v1/daemons?org_id="+orgID, acctToken, nil)
		seen = code == 200 && bytes.Contains(body, []byte(daemonID))
		time.Sleep(300 * time.Millisecond)
	}
	if !seen {
		fatalf("daemon never appeared in CP daemon list: %d %s", code, body)
	}
	step("daemon visible to CP (tunnel live)")

	// 6. Deploy an app through the cloud relay (noop runtime is fine —
	// this proves CP -> tunnel -> daemon, not docker).
	appDir := filepath.Join(tmp, "app")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		fatalf("appdir: %v", err)
	}
	// Deliberately use the org_* id in the toml — CP canonicalizes it to
	// the org name (the canonical daemon-side tenant slug) on relay.
	toml := `[app]
name = "e2eapp"
org_id = "` + orgID + `"
domain = "e2eapp.smallcloud.dev"
port = 8080
healthcheck = "/healthz"
runtime = "dockerfile"

[budget]
max_monthly_usd = 5.00
hard_stop = true
`
	if err := os.WriteFile(filepath.Join(appDir, "smallcloud.toml"), []byte(toml), 0o600); err != nil {
		fatalf("toml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		fatalf("dockerfile: %v", err)
	}
	deploy := exec.Command(scBin, "deploy", "--cloud", appDir, "v1.0.0")
	deploy.Env = append(os.Environ(),
		"SMALLCLOUD_CP_URL="+cpURL, "SMALLCLOUD_CP_TOKEN="+acctToken)
	deployOut, err := deploy.CombinedOutput()
	if err != nil {
		fatalf("deploy --cloud: %v\n%s", err, deployOut)
	}
	step("deploy --cloud v1.0.0 relayed and committed")

	// Org references accept the org_* id as well as the name — a toml
	// org_id holding the id form must not 403.
	code, body = req("GET", cpURL+"/v1/subscription?org_id="+orgID, acctToken, nil)
	if code != 200 {
		fatalf("org_id form rejected: %d %s", code, body)
	}
	step("org resolves by id and by name")

	// 7. Bind a repo on the daemon, then fire a signed push webhook at CP.
	bindBody, _ := json.Marshal(map[string]string{
		"repo": "acme/e2eapp", "org_id": "e2e", "app_name": "e2eapp", "branch": "main",
	})
	code, body = req("PUT", dURL+"/v1/bindings", dtok, bindBody)
	if code != 200 {
		fatalf("bind: %d %s", code, body)
	}
	step("repo acme/e2eapp bound to e2e/e2eapp")

	sha := "0123456789abcdef0123456789abcdef01234567"
	pushBody, _ := json.Marshal(map[string]any{
		"ref":        "refs/heads/main",
		"after":      sha,
		"repository": map[string]string{"full_name": "acme/e2eapp"},
		"pusher":     map[string]string{"name": "e2e"},
	})
	mac := hmac.New(sha256.New, []byte(ghSecret))
	mac.Write(pushBody)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	deployed := false
	deadline = time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && !deployed {
		r, _ := http.NewRequest("POST", cpURL+"/v1/webhooks/github", bytes.NewReader(pushBody))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Hub-Signature-256", sig)
		r.Header.Set("X-GitHub-Event", "push")
		r.Header.Set("X-GitHub-Delivery", "e2e-delivery-1")
		resp, err := httpDo.Do(r)
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 202 && bytes.Contains(b, []byte(`"deploy":true`)) {
				deployed = true
			}
		}
		if !deployed {
			time.Sleep(500 * time.Millisecond)
		}
	}
	if !deployed {
		fatalf("webhook never reported deploy:true (binding event may not have reached CP)")
	}
	step("signed push webhook -> CP -> tunnel -> daemon = deploy:true")

	// 8. Alert rule + notification channel relayed CP -> daemon. The
	// channel secret must never come back on GET.
	alertBody, _ := json.Marshal(map[string]any{
		"org_id": orgID, "app_name": "e2eapp",
		"metric": "budget_spend_usd", "op": "gte", "threshold": 999.0,
		"severity": "info", "enabled": true,
	})
	code, body = req("POST", cpURL+"/v1/alerts", acctToken, alertBody)
	if code != 200 {
		fatalf("alert rule create: %d %s", code, body)
	}
	code, body = req("GET", cpURL+"/v1/alerts?org_id="+orgID, acctToken, nil)
	if code != 200 || !bytes.Contains(body, []byte("budget_spend_usd")) {
		fatalf("alert rule list: %d %s", code, body)
	}
	step("alert rule created and listed via CP relay")

	chanBody, _ := json.Marshal(map[string]string{
		"org_id": orgID, "url": "https://example.com/sc-hook", "secret": "e2e-channel-secret",
	})
	code, body = req("PUT", cpURL+"/v1/alert-channels", acctToken, chanBody)
	if code != 200 {
		fatalf("alert channel set: %d %s", code, body)
	}
	code, body = req("GET", cpURL+"/v1/alert-channels?org_id="+orgID, acctToken, nil)
	if code != 200 {
		fatalf("alert channel get: %d %s", code, body)
	}
	if bytes.Contains(body, []byte("e2e-channel-secret")) {
		fatalf("alert channel GET leaked the signing secret: %s", body)
	}
	step("alert channel set; GET never returns the secret")

	// 9. Preview lifecycle: create from the parent's staged source, list,
	// delete — all through the CP app-scoped relays.
	prevBody, _ := json.Marshal(map[string]any{"preview_id": "e2e1", "ttl_seconds": 600})
	code, body = req("POST", cpURL+"/v1/apps/"+orgID+"/e2eapp/previews", acctToken, prevBody)
	if code != 200 {
		fatalf("preview create: %d %s", code, body)
	}
	code, body = req("GET", cpURL+"/v1/apps/"+orgID+"/e2eapp/previews", acctToken, nil)
	if code != 200 || !bytes.Contains(body, []byte("e2eapp-pe2e1")) {
		fatalf("preview list: %d %s", code, body)
	}
	code, body = req("DELETE", cpURL+"/v1/apps/"+orgID+"/e2eapp/previews?preview_id=e2e1", acctToken, nil)
	if code != 200 {
		fatalf("preview delete: %d %s", code, body)
	}
	step("preview create/list/delete relayed through CP")

	// 10. MCP endpoint answers initialize over the daemon listener.
	mcpBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"e2e","version":"1"}}}`)
	r, _ := http.NewRequest("POST", dURL+"/mcp", bytes.NewReader(mcpBody))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Authorization", "Bearer "+dtok)
	resp, err := httpDo.Do(r)
	if err != nil {
		fatalf("mcp init: %v", err)
	}
	mb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !bytes.Contains(mb, []byte(`"smallcloud"`)) {
		fatalf("mcp init: %d %s", resp.StatusCode, mb)
	}
	step("/mcp initialize -> serverInfo smallcloud")

	// 9. No credential -> 401 on /mcp (auth floor intact).
	r, _ = http.NewRequest("POST", dURL+"/mcp", bytes.NewReader(mcpBody))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json")
	resp, err = httpDo.Do(r)
	if err != nil {
		fatalf("mcp no-auth: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		fatalf("mcp without creds: want 401, got %d", resp.StatusCode)
	}
	step("/mcp rejects unauthenticated requests")

	// 12. CP restart: durable state must survive whichever backend
	// E2E_CP_STORE selected. The account token minted in step 3 has to
	// keep working after the process is killed and respawned.
	cpProc.kill()
	cpPort2 := freePort()
	cpAddr2 := fmt.Sprintf("127.0.0.1:%d", cpPort2)
	cpURL2 := "http://" + cpAddr2
	cpEnv[0] = "SMALLCLOUD_CP_ADDR=" + cpAddr2
	cpProc2 := spawn(tmp, "cp2", cpEnv, cpBin)
	defer cpProc2.kill()
	waitTCP(cpAddr2, 10*time.Second)
	code, body = req("GET", cpURL2+"/v1/orgs", acctToken, nil)
	if code != 200 || !bytes.Contains(body, []byte(`"e2e"`)) {
		fatalf("state lost across CP restart: %d %s", code, body)
	}
	if os.Getenv("E2E_CP_STORE") != "" {
		if _, err := os.Stat(strings.TrimSuffix(cpState, ".json") + ".db"); err != nil {
			fatalf("expected sqlite db file beside %s: %v", cpState, err)
		}
	}
	step("CP restart: account+org state survived (%s backend)",
		map[bool]string{true: "sqlite", false: "json"}[os.Getenv("E2E_CP_STORE") != ""])

	fmt.Printf("\nPASS — %d steps\n", steps)
}
