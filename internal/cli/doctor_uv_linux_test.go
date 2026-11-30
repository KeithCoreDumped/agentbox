package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// uv = true without host uv is one error: the workspace grant check reports
// it, so the tool section does not repeat it for that container.
func TestDoctorReportsMissingHostUVOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	noHostTools(t)
	root, err := workspace.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Doctor only reports uv grants for containers of registered workspaces.
	if _, err := workspace.Manage(root, "default"); err != nil {
		t.Fatal(err)
	}
	dockerDir := t.TempDir()
	stub := `#!/bin/sh
case "$1" in
  ps) printf 'cid123\n' ;;
  inspect) printf '%s\n' '[{"Id":"cid123","Name":"/agentbox-x","State":{"Status":"exited"},"Config":{"Labels":{"agentbox.managed":"true","agentbox.uv":"true","agentbox.workspace-id":"` + workspace.ID(root, "default") + `","agentbox.workspace":"` + root + `","agentbox.profile":"default"}}}]' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(scopedFixture(stub)), 0o755); err != nil {
		t.Fatal(err)
	}
	// PATH holds only the docker stub, so the host has no uv.
	t.Setenv("PATH", dockerDir)
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		grant string
		fail  bool
	}{
		{"uv = true\n", false},
		// The grant no longer requests uv, but the container still uses it.
		{"", true},
	} {
		if err := os.WriteFile(path, []byte("workspace = "+strconv.Quote(root)+"\n"+tc.grant), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := grants.LoadWithConda(root, "default", ""); errors.Is(err, grants.ErrHostUVMissing) == tc.fail {
			t.Fatalf("grant %q: %v", tc.grant, err)
		}
		var out bytes.Buffer
		d := &doctor{out: &out}
		d.toolLayer(config.Config{})
		got := out.String()
		if strings.Contains(got, "host uv not found but agentbox-x") != tc.fail {
			t.Fatalf("grant %q:\n%s", tc.grant, got)
		}
	}
}
