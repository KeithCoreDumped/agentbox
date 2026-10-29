//go:build darwin || linux

package shim

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
)

// TestManagedMissingHostCLIFailsFast: without the requested host CLI the
// tool layer cannot provide it, so the shim fails before provisioning.
func TestManagedMissingHostCLIFailsFast(t *testing.T) {
	h := setupHelper(t, fakeCLI)
	ws, _, _, _, stubDir := setupManaged(t, &h)
	stdout, stderr, code := h.runCwd(t, ws, []string{"codex", "app-server"}, "AGENTBOX_TEST_ROLE=codex", "AGENTBOX_TEST_NO_HOST_TOOL=1", "CODEX_HOME="+t.TempDir())
	if code != 127 || stdout != "" || !strings.Contains(stderr, "host codex not found") || !strings.Contains(stderr, "install codex on the host") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %s", code, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(stubDir, "created")); !os.IsNotExist(err) {
		t.Fatal("container was provisioned for a missing host CLI")
	}
}

func TestUnavailableToolGuidance(t *testing.T) {
	if got := unavailableHint("codex", tools.Entry{Network: true}); got != tools.MirrorHint {
		t.Fatalf("network hint = %q", got)
	}
	if got := unavailableHint("codex", tools.Entry{Problem: tools.ProblemUnavailable}); !strings.Contains(got, "host codex installation") {
		t.Fatalf("host hint = %q", got)
	}
	missing := map[string]tools.Entry{"uv": {Problem: tools.ProblemHostMissing}}
	granted := container.Info{Labels: map[string]string{uvcache.Label: "true"}}
	if w := uvHostMissing(granted, missing); !strings.HasPrefix(w, uvHostMissingPrefix) || !strings.Contains(w, "uv = true but the host has no uv") {
		t.Fatalf("uv = true without host uv: %q", w)
	}
	if w := uvHostMissing(container.Info{Labels: map[string]string{}}, missing); w != "" {
		t.Fatalf("ungranted container reported: %q", w)
	}
	if w := uvHostMissing(granted, map[string]tools.Entry{"uv": {Directory: "0.9.7-x"}}); w != "" {
		t.Fatalf("host uv present reported: %q", w)
	}
}
