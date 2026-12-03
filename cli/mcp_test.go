package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/creova-gif/smallcloud/daemon"
)

func mcpPost(t *testing.T, url, token, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post /mcp: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestMCPStreamableEndpoint(t *testing.T) {
	d := daemon.NewDaemon(t.TempDir(), t.TempDir())
	d.SetMCPHandler(newMCPHandler(d, "admintok"))
	srv := httptest.NewServer(d.HandlerWithAuth("admintok"))
	defer srv.Close()

	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

	// No credential → 401.
	if code, _ := mcpPost(t, srv.URL, "", init); code != http.StatusUnauthorized {
		t.Fatalf("no creds: want 401, got %d", code)
	}

	// Admin token → initialize OK.
	code, body := mcpPost(t, srv.URL, "admintok", init)
	if code != http.StatusOK || !strings.Contains(body, `"serverInfo"`) {
		t.Fatalf("admin init: %d %s", code, body)
	}

	// Scoped org token reaches /mcp (exempt from route-level authorize)…
	_, secret, err := d.MintToken("scoped", "acme", "")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if code, body = mcpPost(t, srv.URL, secret, init); code != http.StatusOK {
		t.Fatalf("scoped init: %d %s", code, body)
	}

	// …but token_list is scope-bound: the scoped token sees only records
	// inside its own org, never admin ("*") or foreign-org tokens.
	call := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"token_list","arguments":{}}}`
	code, body = mcpPost(t, srv.URL, secret, call)
	if code != http.StatusOK {
		t.Fatalf("scoped token_list call: %d %s", code, body)
	}
	if !strings.Contains(body, `"org_scope":"acme"`) || strings.Contains(body, `"org_scope":"*"`) {
		t.Fatalf("expected scope-bound token list, got: %s", body)
	}
}
