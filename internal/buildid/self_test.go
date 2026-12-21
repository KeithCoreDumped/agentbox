package buildid

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const selfProbeEnv = "AGENTBOX_BUILDID_SELF_PROBE"

func TestMain(m *testing.M) {
	if os.Getenv(selfProbeEnv) == "1" {
		p, err := Self()
		if err != nil {
			os.Stderr.WriteString(err.Error())
			os.Exit(1)
		}
		os.Stdout.WriteString(p)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// A process started through a shim link (claude -> agentbox) must still
// name the real binary, so rerunning itself keeps the agentbox role.
func TestSelfResolvesShimLink(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(exe)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "claude")
	if err := os.Symlink(want, link); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(link)
	cmd.Env = append(os.Environ(), selfProbeEnv+"=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	got := strings.TrimSpace(string(out))
	if got != want {
		t.Fatalf("Self() through %s = %q, want %q", link, got, want)
	}
}
