package tools

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

func nativeFixture(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("Linux ELF fixture")
	}
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(exe)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.MkdirAll(filepath.Dir(path), 0o700); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(path, b, 0o755); e != nil {
		t.Fatal(e)
	}
}
func cachedVersion(t *testing.T, root string) {
	t.Helper()
	id, e := sourceIdentity(root)
	if e != nil {
		t.Fatal(e)
	}
	cache := filepath.Join(paths.StateDir(), "tools", "versions", id+".json")
	if e = os.MkdirAll(filepath.Dir(cache), 0o700); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(cache, []byte(`"1.2.3"`), 0o600); e != nil {
		t.Fatal(e)
	}
}

func TestResolveEnsureStableIdentityAndSameVersionReplacement(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := t.TempDir()
	source := filepath.Join(t.TempDir(), "claude")
	nativeFixture(t, source)
	cachedVersion(t, source)
	s, e := Resolve("claude", source, runtime.GOARCH)
	if e != nil || s.Reason != "" {
		t.Fatalf("%+v %v", s, e)
	}
	one, e := Ensure(root, s)
	if e != nil {
		t.Fatal(e)
	}
	again, e := Resolve("claude", source, runtime.GOARCH)
	if e != nil {
		t.Fatal(e)
	}
	two, e := Ensure(root, again)
	if e != nil || one.Directory != two.Directory || one.Identity != two.Identity {
		t.Fatalf("unstable source: %v %+v %+v", e, one, two)
	}
	a, e := os.Stat(source)
	if e != nil {
		t.Fatal(e)
	}
	b, e := os.Stat(filepath.Join(root, "claude", one.Directory, "claude"))
	if e != nil {
		t.Fatal(e)
	}
	if one.Method != "hardlink" || !os.SameFile(a, b) {
		t.Fatal("source was not hardlinked")
	}
	// Rename a new same-version installation over the host entry. Existing linked
	// files and directory must stay usable by running sessions.
	replacement := source + ".new"
	nativeFixture(t, replacement)
	if e = os.Rename(replacement, source); e != nil {
		t.Fatal(e)
	}
	cachedVersion(t, source)
	s, e = Resolve("claude", source, runtime.GOARCH)
	if e != nil {
		t.Fatal(e)
	}
	newEntry, e := Ensure(root, s)
	if e != nil {
		t.Fatal(e)
	}
	if newEntry.Directory == one.Directory {
		t.Fatal("same-version replacement overwrote active directory")
	}
	old, e := os.Stat(filepath.Join(root, "claude", one.Directory, "claude"))
	if e != nil || !os.SameFile(old, a) {
		t.Fatalf("old inode was replaced: %v", e)
	}
	entries, e := os.ReadDir(filepath.Join(root, "claude"))
	if e != nil {
		t.Fatal(e)
	}
	versions := 0
	for _, f := range entries {
		if f.IsDir() {
			versions++
		}
	}
	if versions != 2 {
		t.Fatalf("wanted two immutable installs, got %d", versions)
	}
}

func TestDynamicMuslELFRejected(t *testing.T) {
	// Minimal ELF64 header and one PT_INTERP entry; no tool execution is needed.
	b := make([]byte, 128)
	copy(b, "\x7fELF")
	b[4] = 2
	b[5] = 1
	b[6] = 1
	binary.LittleEndian.PutUint16(b[16:], 2)
	binary.LittleEndian.PutUint16(b[18:], 62)
	binary.LittleEndian.PutUint32(b[20:], 1)
	binary.LittleEndian.PutUint64(b[32:], 64)
	binary.LittleEndian.PutUint16(b[52:], 64)
	binary.LittleEndian.PutUint16(b[54:], 56)
	binary.LittleEndian.PutUint16(b[56:], 1)
	interp := []byte("/lib/ld-musl-x86_64.so.1\x00")
	binary.LittleEndian.PutUint32(b[64:], 3)
	binary.LittleEndian.PutUint64(b[72:], 128)
	binary.LittleEndian.PutUint64(b[96:], uint64(len(interp)))
	binary.LittleEndian.PutUint64(b[104:], uint64(len(interp)))
	b = append(b, interp...)
	p := filepath.Join(t.TempDir(), "dynamic-musl")
	if e := os.WriteFile(p, b, 0o755); e != nil {
		t.Fatal(e)
	}
	if e := CheckELF(p, "amd64"); e == nil || !strings.Contains(e.Error(), "musl") {
		t.Fatalf("dynamic musl accepted: %v", e)
	}
}

func TestRefreshRejectsContainerSymlinkEscape(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	run := t.TempDir()
	outside := t.TempDir()
	if e := os.MkdirAll(filepath.Join(run, "tools"), 0o700); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(outside, filepath.Join(run, "tools", "bin")); e != nil {
		t.Fatal(e)
	}
	resolved := false
	_, e := Refresh(run, Options{Resolve: func(string) string { resolved = true; return "" }})
	if e == nil {
		t.Fatal("container controlled tools/bin escaped RunDir")
	}
	if resolved {
		t.Fatal("invalid run path must fail before resolving/downloading tools")
	}
	entries, e := os.ReadDir(outside)
	if e != nil || len(entries) != 0 {
		t.Fatalf("modified external directory: %v %v", entries, e)
	}
}

func TestCCStatuslineLauncherResolvesSymlink(t *testing.T) {
	source := t.TempDir()
	if e := os.MkdirAll(filepath.Join(source, "dist"), 0o700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(source, "dist", "ccstatusline.js"), []byte("console.log('launcher-ok')\n"), 0o644); e != nil {
		t.Fatal(e)
	}
	root := t.TempDir()
	id, e := sourceIdentity(source)
	if e != nil {
		t.Fatal(e)
	}
	entry, e := Ensure(root, Source{Name: "ccstatusline", Root: source, Version: "1.2.3", Identity: id, Executables: map[string]string{"ccstatusline": "dist/ccstatusline.js"}})
	if e != nil {
		t.Fatal(e)
	}
	launcher := filepath.Join(root, "ccstatusline", entry.Directory, entry.Executables["ccstatusline"])
	link := filepath.Join(t.TempDir(), "ccstatusline")
	if e = os.Symlink(launcher, link); e != nil {
		t.Fatal(e)
	}
	// Validate the generated shell on all Unix hosts. Run through its real symlink
	// when the image's fixed Node path exists on this test host as well.
	if out, e := exec.Command("sh", "-n", link).CombinedOutput(); e != nil {
		t.Fatalf("launcher syntax: %s %v", out, e)
	}
	if _, e = os.Stat("/usr/local/bin/node"); e == nil {
		out, e := exec.Command(link).CombinedOutput()
		if e != nil || strings.TrimSpace(string(out)) != "launcher-ok" {
			t.Fatalf("launcher via PATH symlink: %s %v", out, e)
		}
	} else {
		t.Log("fixed image Node path absent on host; execution covered by container acceptance")
	}
}

func TestEnsureReservedFilesNeverModifyHardlinkedSources(t *testing.T) {
	source := t.TempDir()
	os.Mkdir(filepath.Join(source, "bin"), 0755)
	for _, name := range []string{".agentbox-source.json", "bin/ccstatusline"} {
		if err := os.WriteFile(filepath.Join(source, name), []byte("original-"+name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	os.Mkdir(filepath.Join(source, "dist"), 0755)
	os.WriteFile(filepath.Join(source, "dist", "ccstatusline.js"), []byte("console.log('ok')"), 0644)
	id, err := sourceIdentity(source)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Ensure(t.TempDir(), Source{Name: "ccstatusline", Root: source, Version: "1.0.0", Identity: id, Executables: map[string]string{"ccstatusline": "dist/ccstatusline.js"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".agentbox-source.json", "bin/ccstatusline"} {
		b, err := os.ReadFile(filepath.Join(source, name))
		if err != nil || string(b) != "original-"+name {
			t.Fatalf("host source changed: %s %q %v", name, b, err)
		}
	}
}
func TestUVSourceIdentityIncludesUVX(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux native tool")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	uv, uvx := filepath.Join(dir, "uv"), filepath.Join(dir, "uvx")
	cmd := exec.Command("cc", "-x", "c", "-", "-o", uv)
	cmd.Stdin = strings.NewReader("#include <stdio.h>\nint main(void){puts(\"1.2.3\");return 0;}\n")
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("fixture: %s %v", b, e)
	}
	data, e := os.ReadFile(uv)
	if e != nil {
		t.Fatal(e)
	}
	os.WriteFile(uvx, data, 0755)
	one, e := Resolve("uv", uv, runtime.GOARCH)
	if e != nil {
		t.Fatal(e)
	}
	replacement := uvx + ".new"
	os.WriteFile(replacement, data, 0755)
	os.Rename(replacement, uvx)
	two, e := Resolve("uv", uv, runtime.GOARCH)
	if e != nil || one.Identity == two.Identity {
		t.Fatalf("uvx-only replacement must invalidate package: %s %s %v", one.Identity, two.Identity, e)
	}
}

func TestRefreshUVLauncherGrantAndRevocation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	old := Names
	Names = []string{"uv"}
	defer func() { Names = old }()
	source := filepath.Join(t.TempDir(), "uv")
	nativeFixture(t, source)
	cachedVersion(t, source)
	run := t.TempDir()
	opts := Options{UVLinks: true, Resolve: func(string) string { return source }}
	entries, e := Refresh(run, opts)
	if e != nil || entries["uv"].Directory == "" {
		t.Fatal(entries, e)
	}
	link := filepath.Join(run, "tools", "bin", "uv")
	if target, e := os.Readlink(link); e != nil || target != "/usr/local/bin/agentbox-exec" {
		t.Fatal(target, e)
	}
	opts.UVLinks = false
	if _, e = Refresh(run, opts); e != nil {
		t.Fatal(e)
	}
	if target, e := os.Readlink(link); e != nil || target != Link("uv", "uv") {
		t.Fatal(target, e)
	}
}
