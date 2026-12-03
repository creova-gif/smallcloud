package cli

import (
	"os"
	"strings"
	"testing"
)

// The release workflow must publish every shipped binary; a new cmd/ entry
// without a build step ships source users cannot download.
func TestReleaseWorkflowBuildsAllBinaries(t *testing.T) {
	wf, err := os.ReadFile("../.github/workflows/release.yml")
	if err != nil {
		t.Fatalf("read release.yml: %v", err)
	}
	for _, bin := range []string{"./cli/cmd/smallcloud", "./cli/cmd/smallcloud-cp"} {
		if !strings.Contains(string(wf), bin) {
			t.Errorf("release.yml does not build %s", bin)
		}
	}
	for _, out := range []string{"dist/smallcloud-", "dist/smallcloud-cp-"} {
		if !strings.Contains(string(wf), out) {
			t.Errorf("release.yml does not emit %s artifacts", out)
		}
	}
}
