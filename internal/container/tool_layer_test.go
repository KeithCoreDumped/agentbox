package container

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

func TestToolRecordsRejectsFIFOAndOversizedReport(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := paths.RunDir("fixture")
	os.MkdirAll(dir, 0755)
	path := filepath.Join(dir, "tools.json")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	if table := ToolRecords(Info{Name: "fixture"}); table != nil {
		t.Fatal("FIFO accepted")
	}
	os.Remove(path)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Truncate(2 << 20)
	f.Close()
	if table := ToolRecords(Info{Name: "fixture"}); table != nil {
		t.Fatal("oversized report accepted")
	}
}

func TestToolShadowWarningsCoverUpdaterTargets(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
printf '%s\n' "$@" > "$0.args"
printf '/home/u/.codex/packages\n/usr/local/lib/node_modules/@openai/codex\n'
`)
	warnings, err := ToolShadowWarnings(Info{ID: "c1"})
	if err != nil || len(warnings) != 2 || !strings.Contains(warnings[0], "/home/u/.codex/packages") {
		t.Fatalf("%v %v", warnings, err)
	}
	b, _ := os.ReadFile(dockerBin + ".args")
	for _, p := range []string{".local/share/claude/versions", ".codex/packages", ".grok/downloads", ".local/bin/grok", "/usr/local/lib/node_modules/@anthropic-ai/claude-code", "/usr/local/bin/codex"} {
		if !strings.Contains(string(b), p) {
			t.Fatalf("shadow check misses %s", p)
		}
	}
}

func TestCreateRejectsHeterogeneousImageArch(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux host check")
	}
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	fakeDocker(t, "#!/bin/sh\nexit 0\n")
	p := filepath.Join(t.TempDir(), "docker")
	os.WriteFile(p, []byte("#!/bin/sh\nif [ \"$1\" = image ]; then echo "+other+"; exit 0; fi\nexit 0\n"), 0o755)
	dockerBin = p
	err := createWorkspaceContainer(&createOpts{ImageTag: "img"})
	if err == nil || !strings.Contains(err.Error(), "heterogeneous image arch unsupported") {
		t.Fatalf("got %v", err)
	}
}
