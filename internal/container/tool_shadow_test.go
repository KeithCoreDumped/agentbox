package container

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestShadowScriptListsDailyToolLocations(t *testing.T) {
	home := t.TempDir()
	for _, p := range []string{".local/bin/uv", ".local/bin/uvx", ".local/bin/gh", ".cargo/bin/uv", ".local/bin/codex"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, p), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Project venvs are not scanned: pip-installed uv there is not a shadow.
	if err := os.MkdirAll(filepath.Join(home, "project", ".venv", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "project", ".venv", "bin", "uv"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", shadowScript)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{".local/bin/uv\n", ".local/bin/uvx\n", ".local/bin/gh\n", ".cargo/bin/uv\n", ".local/bin/codex\n"} {
		if !strings.Contains(string(out), home+"/"+want) {
			t.Errorf("missing %s in %q", want, out)
		}
	}
	if strings.Contains(string(out), ".venv") {
		t.Fatalf("venv uv reported: %q", out)
	}
}

func TestShadowWarningsOnlyWhenHostProvidesTool(t *testing.T) {
	out := "/home/u/.local/bin/uv\n/home/u/.cargo/bin/uvx\n/usr/bin/gh\n/usr/local/bin/codex\n"
	none := shadowWarnings(out, func(string) bool { return false })
	if len(none) != 1 || !strings.Contains(none[0], "/usr/local/bin/codex") {
		t.Fatalf("self-installed uv/gh without host tools reported: %v", none)
	}
	onlyUV := shadowWarnings(out, func(name string) bool { return name == "uv" })
	got := strings.Join(onlyUV, "\n")
	if len(onlyUV) != 3 || !strings.Contains(got, "shadow uv installation at /home/u/.local/bin/uv") || !strings.Contains(got, "/home/u/.cargo/bin/uvx") || strings.Contains(got, "/usr/bin/gh") {
		t.Fatalf("host uv: %v", onlyUV)
	}
	all := shadowWarnings(out, func(string) bool { return true })
	if len(all) != 4 || !strings.Contains(strings.Join(all, "\n"), "shadow gh installation at /usr/bin/gh; the host provides gh") {
		t.Fatalf("host uv and gh: %v", all)
	}
}
