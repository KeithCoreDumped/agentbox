package container

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/homes"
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

func TestToolMountPointScriptCreatesOwnedParents(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("script targets the Debian image (GNU stat)")
	}
	home := t.TempDir()
	// An existing user directory keeps its mode and content.
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func() ([]byte, error) {
		args := append([]string{"-c", toolMountPointScript, "sh", home, fmt.Sprint(os.Getuid()), fmt.Sprint(os.Getgid())}, homes.ToolUpdateDirs...)
		return exec.Command("sh", args...).CombinedOutput()
	}
	for i := 0; i < 2; i++ {
		if out, err := run(); err != nil {
			t.Fatalf("run %d: %v: %s", i, err, out)
		}
	}
	for _, rel := range []string{".local", ".local/share", ".local/share/claude", ".codex/packages", ".grok", ".grok/downloads"} {
		fi, err := os.Lstat(filepath.Join(home, rel))
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", rel, fi, err)
		}
		if st := fi.Sys().(*syscall.Stat_t); int(st.Uid) != os.Getuid() {
			t.Fatalf("%s owned by %d", rel, st.Uid)
		}
	}
	if fi, _ := os.Stat(filepath.Join(home, ".codex")); fi.Mode().Perm() != 0o755 {
		t.Fatalf("existing .codex mode changed to %v", fi.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "config.toml")); err != nil {
		t.Fatal(err)
	}
}

func TestToolMountPointScriptRejectsSymlink(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("script targets the Debian image (GNU stat)")
	}
	home, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(home, ".grok")); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", "-c", toolMountPointScript, "sh", home, fmt.Sprint(os.Getuid()), fmt.Sprint(os.Getgid()), ".grok/downloads").CombinedOutput()
	if err == nil || !strings.Contains(string(out), ".grok is a symlink") {
		t.Fatalf("err=%v out=%s", err, out)
	}
	if _, err := os.Lstat(filepath.Join(elsewhere, "downloads")); !os.IsNotExist(err) {
		t.Fatalf("followed symlink: %v", err)
	}
}
