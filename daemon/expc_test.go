package daemon

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/creova-gif/smallcloud/pkg/detect"
)

// zeroConfigDeploy stages a Dockerfile-less source and deploys it with
// the given smallcloud runtime value.
func zeroConfigDeploy(t *testing.T, runtime string, files map[string]string) (*Daemon, string, error) {
	t.Helper()
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetStateDir(t.TempDir(), 1<<20)
	rt := &stubContainerRuntime{upstream: "127.0.0.1:18001"}
	d.SetRuntime(rt)

	ref, buildDir, err := d.Sources().StageUpload("org-alpha", "micro-crm", "", bytes.NewReader(tarBytes(t, files)))
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	cfg := sampleConfig()
	cfg.App.Runtime = runtime
	res, err := d.DeployWithSource(cfg, "v1", ref)
	if err != nil {
		return d, buildDir, err
	}
	if res == nil {
		t.Fatal("expected deployment result")
	}
	return d, buildDir, nil
}

func TestZeroConfigGeneratesDockerfile(t *testing.T) {
	_, buildDir, err := zeroConfigDeploy(t, "auto", map[string]string{
		"go.mod":  "module app\n",
		"main.go": "package main\nfunc main() {}\n",
	})
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	df, err := os.ReadFile(filepath.Join(buildDir, "Dockerfile"))
	if err != nil {
		t.Fatalf("expected generated Dockerfile: %v", err)
	}
	if !strings.Contains(string(df), "golang:") {
		t.Fatalf("expected go runtime image, got:\n%s", df)
	}
}

func TestZeroConfigExplicitDockerfileWins(t *testing.T) {
	_, buildDir, err := zeroConfigDeploy(t, "auto", map[string]string{
		"Dockerfile": "FROM scratch\n",
		"main.go":    "package main\nfunc main() {}\n",
	})
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	df, _ := os.ReadFile(filepath.Join(buildDir, "Dockerfile"))
	if string(df) != "FROM scratch\n" {
		t.Fatalf("explicit Dockerfile was overwritten:\n%s", df)
	}
}

func TestZeroConfigDockerfileMissing(t *testing.T) {
	_, _, err := zeroConfigDeploy(t, "dockerfile", map[string]string{
		"main.go": "package main\nfunc main() {}\n",
	})
	if !errors.Is(err, ErrDockerfileMissing) {
		t.Fatalf("expected ErrDockerfileMissing, got %v", err)
	}
}

func TestZeroConfigUnsupportedRuntime(t *testing.T) {
	_, _, err := zeroConfigDeploy(t, "auto", map[string]string{
		"README.md": "nothing buildable\n",
	})
	if !errors.Is(err, detect.ErrRuntimeUnsupported) {
		t.Fatalf("expected ErrRuntimeUnsupported, got %v", err)
	}
}

func TestZeroConfigForcedRuntime(t *testing.T) {
	_, buildDir, err := zeroConfigDeploy(t, "python", map[string]string{
		"main.go": "package main\nfunc main() {}\n", // markers lie; config wins
	})
	if err != nil {
		t.Fatalf("deploy: %v", err)
	}
	df, err := os.ReadFile(filepath.Join(buildDir, "Dockerfile"))
	if err != nil {
		t.Fatalf("expected generated Dockerfile: %v", err)
	}
	if !strings.Contains(string(df), "uvicorn") {
		t.Fatalf("expected python runtime, got:\n%s", df)
	}
}

func TestZeroConfigLocalDeployUnchanged(t *testing.T) {
	// sourceRef == "" keeps buildDir="." — zero-config never writes into a
	// caller's working tree (stub runtime doesn't build, so "." needs no
	// Dockerfile here).
	d := NewDaemon(t.TempDir(), t.TempDir())
	d.SetRuntime(&stubContainerRuntime{upstream: "127.0.0.1:18001"})
	cfg := sampleConfig()
	cfg.App.Runtime = "auto"
	if _, err := d.Deploy(cfg, "v1"); err != nil {
		t.Fatalf("local deploy should not require detection: %v", err)
	}
}
