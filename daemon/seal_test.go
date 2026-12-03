package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSealEnvRoundTrip(t *testing.T) {
	key := deriveStateKey("test-passphrase")
	sealed, err := sealEnvMap(key, map[string]string{"DB_URL": "postgres://x", "EMPTY": ""})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed["DB_URL"], sealPrefix) {
		t.Fatalf("expected sealed value, got %q", sealed["DB_URL"])
	}
	out, err := unsealEnvMap(key, sealed)
	if err != nil {
		t.Fatal(err)
	}
	if out["DB_URL"] != "postgres://x" || out["EMPTY"] != "" {
		t.Fatalf("roundtrip mismatch: %v", out)
	}
}

func TestUnsealWrongKeyFails(t *testing.T) {
	sealed, err := sealEnvMap(deriveStateKey("a"), map[string]string{"K": "v"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unsealEnvMap(deriveStateKey("b"), sealed); err == nil {
		t.Fatal("expected unseal failure with wrong key")
	}
}

func TestStateEncryptsEnvAtRest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	d := NewDaemon(filepath.Join(dir, "cg"), filepath.Join(dir, "rep"))
	d.SetStateKey("state-key-1")
	d.appMeta["acme/demo"] = AppMeta{OrgID: "acme", AppName: "demo",
		Env: map[string]string{"SECRET_TOKEN": "supersecret-value"}}
	if err := d.SaveState(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "supersecret-value") {
		t.Fatal("plaintext secret persisted to state.json")
	}
	if !strings.Contains(string(raw), sealPrefix) {
		t.Fatal("expected sealed values in state.json")
	}

	d2 := NewDaemon(filepath.Join(dir, "cg2"), filepath.Join(dir, "rep2"))
	d2.SetStateKey("state-key-1")
	if err := d2.LoadState(path); err != nil {
		t.Fatal(err)
	}
	if got := d2.appMeta["acme/demo"].Env["SECRET_TOKEN"]; got != "supersecret-value" {
		t.Fatalf("expected restored plaintext, got %q", got)
	}
}

func TestLoadSealedStateWithoutKeyFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	d := NewDaemon(filepath.Join(dir, "cg"), filepath.Join(dir, "rep"))
	d.SetStateKey("k")
	d.appMeta["acme/demo"] = AppMeta{OrgID: "acme", AppName: "demo",
		Env: map[string]string{"K": "v"}}
	if err := d.SaveState(path); err != nil {
		t.Fatal(err)
	}
	d2 := NewDaemon(filepath.Join(dir, "cg2"), filepath.Join(dir, "rep2"))
	if err := d2.LoadState(path); err == nil {
		t.Fatal("expected refusal to load sealed state without key")
	}
}

func TestPlaintextStateMigratesOnNextSave(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	d := NewDaemon(filepath.Join(dir, "cg"), filepath.Join(dir, "rep"))
	d.appMeta["acme/demo"] = AppMeta{OrgID: "acme", AppName: "demo",
		Env: map[string]string{"K": "plaintext"}}
	if err := d.SaveState(path); err != nil {
		t.Fatal(err)
	}
	d2 := NewDaemon(filepath.Join(dir, "cg2"), filepath.Join(dir, "rep2"))
	d2.SetStateKey("k")
	if err := d2.LoadState(path); err != nil {
		t.Fatal(err)
	}
	if got := d2.appMeta["acme/demo"].Env["K"]; got != "plaintext" {
		t.Fatalf("expected plaintext passthrough, got %q", got)
	}
	if err := d2.SaveState(path); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), `"plaintext"`) {
		t.Fatal("expected sealed env after re-save")
	}
}

func TestSealEnvMapPrefixedPlaintextDoesNotFail(t *testing.T) {
	key := deriveStateKey("k")
	env := map[string]string{"X": "enc:v1:not-a-real-blob"}
	sealed, err := sealEnvMap(key, env)
	if err != nil {
		t.Fatalf("sealEnvMap must not fail on prefix-colliding plaintext: %v", err)
	}
	back, err := unsealEnvMap(key, sealed)
	if err != nil {
		t.Fatalf("unseal: %v", err)
	}
	if back["X"] != "enc:v1:not-a-real-blob" {
		t.Fatalf("round-trip mismatch: %q", back["X"])
	}
}

func TestUnsealEnvMapPrefixedPlaintextDoesNotFail(t *testing.T) {
	key := deriveStateKey("k")
	env := map[string]string{"X": "enc:v1:not-a-real-blob"}
	back, err := unsealEnvMap(key, env)
	if err != nil {
		t.Fatalf("unsealEnvMap must not fail on prefix-colliding plaintext: %v", err)
	}
	if back["X"] != "enc:v1:not-a-real-blob" {
		t.Fatalf("round-trip mismatch: %q", back["X"])
	}
}

func TestSaveStateKeepsLiveReleaseEnvPlaintext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	d := NewDaemon(filepath.Join(dir, "cg"), filepath.Join(dir, "rep"))
	d.SetStateKey("state-key-1")
	relEnv := map[string]string{"DB_URL": "postgres://live-secret"}
	d.appMeta["acme/demo"] = AppMeta{OrgID: "acme", AppName: "demo",
		Env:      map[string]string{"K": "v"},
		Releases: map[string]AppMeta{"rel-1": {OrgID: "acme", AppName: "demo", Env: relEnv}}}
	if err := d.SaveState(path); err != nil {
		t.Fatal(err)
	}
	// The persisted copy is sealed, but the LIVE release spec must keep
	// plaintext env — a shallow copy would have written enc:v1 blobs
	// into d.appMeta, and the next restart would inject them as env.
	live := d.appMeta["acme/demo"].Releases["rel-1"].Env["DB_URL"]
	if live != "postgres://live-secret" {
		t.Fatalf("live release env corrupted by SaveState: %q", live)
	}
	// And a reload still round-trips plaintext.
	d2 := NewDaemon(filepath.Join(dir, "cg2"), filepath.Join(dir, "rep2"))
	d2.SetStateKey("state-key-1")
	if err := d2.LoadState(path); err != nil {
		t.Fatal(err)
	}
	if got := d2.appMeta["acme/demo"].Releases["rel-1"].Env["DB_URL"]; got != "postgres://live-secret" {
		t.Fatalf("reloaded release env = %q", got)
	}
}
