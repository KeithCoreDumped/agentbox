package tools

import (
	"archive/tar"
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/andybalholm/brotli"
)

func fileSource(t *testing.T, name, version, body string) Source {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if e := os.WriteFile(p, []byte(body), 0o755); e != nil {
		t.Fatal(e)
	}
	id, e := sourceIdentity(p)
	if e != nil {
		t.Fatal(e)
	}
	return Source{Name: name, Version: version, Root: p, Identity: id, Executables: map[string]string{name: name}}
}

func TestPublishKeepsCurrentAndPreviousOnly(t *testing.T) {
	root := t.TempDir()
	var dirs []string
	for _, v := range []string{"1.0.0", "1.1.0-beta.1", "1.2.0"} {
		e, err := Ensure(root, fileSource(t, "gh", v, "payload-"+v))
		if err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, e.Directory)
		if v == "1.1.0-beta.1" {
			if err = os.Mkdir(filepath.Join(root, "gh", ".tmp-stale"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	current, err := os.Readlink(filepath.Join(root, "gh", Current))
	if err != nil || current != dirs[2] {
		t.Fatalf("current = %q %v, want %s", current, err, dirs[2])
	}
	b, err := os.ReadFile(filepath.Join(root, "gh", Current, "bin", "gh"))
	if err != nil || string(b) != "payload-1.2.0" {
		t.Fatalf("bin link through current: %q %v", b, err)
	}
	entries, _ := os.ReadDir(filepath.Join(root, "gh"))
	var names []string
	for _, d := range entries {
		names = append(names, d.Name())
	}
	got := strings.Join(names, ",")
	if strings.Contains(got, dirs[0]) || strings.Contains(got, ".tmp-") || !strings.Contains(got, dirs[1]) || !strings.Contains(got, dirs[2]) {
		t.Fatalf("retained %s", got)
	}
	if e, ok := CurrentEntry(root, "gh"); !ok || e.Version != "1.2.0" {
		t.Fatalf("CurrentEntry = %+v %v", e, ok)
	}
}

func TestEnsureReplacesIncompleteVersionDirectory(t *testing.T) {
	root := t.TempDir()
	s := fileSource(t, "gh", "1.0.0", "payload")
	dst := filepath.Join(root, "gh", "1.0.0-"+s.Identity)
	// An interrupted publish without metadata must not fail with ENOTEMPTY forever.
	if err := os.MkdirAll(filepath.Join(dst, "junk"), 0o700); err != nil {
		t.Fatal(err)
	}
	e, err := Ensure(root, s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(dst, "junk")); !os.IsNotExist(err) {
		t.Fatal("incomplete version directory reused")
	}
	if _, err = os.Stat(filepath.Join(root, "gh", e.Directory, "bin", "gh")); err != nil {
		t.Fatal(err)
	}
}

func TestRefreshIsolatesToolFailuresAndFallsBack(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeHTTP(t, func(r *http.Request) (*http.Response, error) {
		t.Errorf("Linux must never download tools: %s", r.URL)
		return nil, errors.New("offline")
	})
	// A previously published gh is kept when preparing the host gh fails.
	if _, err := Ensure(paths.ToolsDir(), fileSource(t, "gh", "2.0.0", "old-gh")); err != nil {
		t.Fatal(err)
	}
	// A published uv is not used once the host no longer has uv.
	if _, err := Ensure(paths.ToolsDir(), fileSource(t, "uv", "0.9.0", "old-uv")); err != nil {
		t.Fatal(err)
	}
	run := t.TempDir()
	resolve := func(name string) string {
		if name == "claude" || name == "gh" {
			return filepath.Join(t.TempDir(), "missing-"+name)
		}
		return ""
	}
	entries, err := Refresh(run, Options{GOOS: "linux", Arch: runtime.GOARCH, Resolve: resolve})
	if err != nil {
		t.Fatalf("one tool failure blocked refresh: %v", err)
	}
	if e := entries["claude"]; e.Reason == "" || e.Directory != "" || e.Problem != ProblemUnavailable {
		t.Fatalf("broken claude published: %+v", e)
	}
	if e := entries["uv"]; e.Reason != HostMissingReason || e.Directory != "" || e.Problem != ProblemHostMissing || e.Network {
		t.Fatalf("host without uv: %+v", e)
	}
	gh := entries["gh"]
	if gh.Directory == "" || gh.Warning == "" || gh.Version != "2.0.0" || gh.Problem != ProblemFallback || gh.Network {
		t.Fatalf("gh did not fall back: %+v", gh)
	}
	if link, err := os.Readlink(filepath.Join(run, "tools", "bin", "gh")); err != nil || link != GuestRoot+"/gh/current/bin/gh" {
		t.Fatalf("gh link %q %v", link, err)
	}
	for _, command := range []string{"claude", "uv", "uvx"} {
		if _, err := os.Lstat(filepath.Join(run, "tools", "bin", command)); !os.IsNotExist(err) {
			t.Fatalf("unavailable %s still linked", command)
		}
	}
	if g := gh.Guest("gh"); g != GuestRoot+"/gh/"+gh.Directory+"/bin/gh" {
		t.Fatal(g)
	}
}

func TestResolveForeignCachesHostVersionByIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	host := filepath.Join(dir, "codex")
	script := "#!/bin/sh\necho x >> '" + count + "'\necho 'codex-cli 1.2.3'\n"
	if err := os.WriteFile(host, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		s, err := resolveForeign("codex", host)
		if err != nil || s.Version != "1.2.3" {
			t.Fatalf("%+v %v", s, err)
		}
	}
	if b, _ := os.ReadFile(count); strings.Count(string(b), "x") != 1 {
		t.Fatalf("host probed %d times", strings.Count(string(b), "x"))
	}
	// A replaced binary has a new identity and is probed again.
	if err := os.WriteFile(host+".new", []byte(script+"# changed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(host+".new", host); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveForeign("codex", host); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(count); strings.Count(string(b), "x") != 2 {
		t.Fatal("replaced host binary used stale cached version")
	}
}

func TestArchiveRejectsSymlinkParentEscape(t *testing.T) {
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(filepath.Dir(victim), "a", "b", "staging")
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := archiveFixture(t, []*tar.Header{
		{Name: "p", Typeflag: tar.TypeSymlink, Linkname: "."},
		{Name: "p/p/p/uv", Typeflag: tar.TypeSymlink, Linkname: "../../../victim"},
	}, nil)
	if err := unpack(raw, dst); err == nil {
		t.Fatal("symlink parent traversal accepted")
	}
	if _, err := findExecutable(dst, "uv"); err == nil {
		t.Fatal("escaping executable found")
	}
	if fi, err := os.Stat(victim); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("host file changed: %v %v", fi, err)
	}
	// Mid-path ".." through a directory symlink is rejected even though it
	// cleans to a path inside the archive.
	raw = archiveFixture(t, []*tar.Header{
		{Name: "p", Typeflag: tar.TypeSymlink, Linkname: "."},
		{Name: "q", Typeflag: tar.TypeSymlink, Linkname: "p/p/../.."},
	}, nil)
	if err := unpack(raw, t.TempDir()); err == nil {
		t.Fatal("symlink target through a symlink accepted")
	}
}

func TestCCStatuslineReusesHostBundleOnAllPlatforms(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeHTTP(t, func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected network request %s", r.URL)
		return response(nil, 500), nil
	})
	for _, tc := range []struct {
		manifest string
		reason   bool
	}{{`{"name":"ccstatusline","version":"2.1.0"}`, false}, {`{"version":"1.0.0","dependencies":{"chalk":"5"}}`, true}} {
		pkg := filepath.Join(t.TempDir(), "node_modules", "ccstatusline")
		os.MkdirAll(filepath.Join(pkg, "dist"), 0o755)
		os.WriteFile(filepath.Join(pkg, "package.json"), []byte(tc.manifest), 0o644)
		// Not executable: the version must come from package.json, never a probe.
		os.WriteFile(filepath.Join(pkg, "dist", "ccstatusline.js"), []byte("console.log('ok')"), 0o644)
		for _, goos := range []string{"linux", "darwin"} {
			e, err := prepare("ccstatusline", Options{GOOS: goos, Arch: runtime.GOARCH, Resolve: func(string) string { return filepath.Join(pkg, "dist", "ccstatusline.js") }})
			if err != nil {
				t.Fatal(err)
			}
			if tc.reason {
				if e.Reason != "upgrade host ccstatusline" || e.Directory != "" {
					t.Fatalf("%s: dependency-bearing package published: %+v", goos, e)
				}
				continue
			}
			if e.Reason != "" || e.Version != "2.1.0" || e.Method != "hardlink" || e.Executables["ccstatusline"] != "bin/ccstatusline" {
				t.Fatalf("%s: %+v", goos, e)
			}
			b, err := os.ReadFile(filepath.Join(paths.ToolsDir(), "ccstatusline", e.Directory, "bin", "ccstatusline"))
			if err != nil || !strings.Contains(string(b), "/../dist/ccstatusline.js") {
				t.Fatalf("launcher %q %v", b, err)
			}
		}
	}
}

func TestGrokBrotliDecodedInGo(t *testing.T) {
	tmp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(tmp, "package", "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	w := brotli.NewWriter(&b)
	w.Write([]byte("grok-binary"))
	w.Close()
	if err := os.WriteFile(filepath.Join(tmp, "package", "bin", "grok.br"), b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := decodeGrok(tmp); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(tmp, "grok"))
	if err != nil || string(got) != "grok-binary" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestActivateWarnsWhenOldVersionCannotBeRemoved(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions as non-root")
	}
	root := t.TempDir()
	old, err := Ensure(root, fileSource(t, "gh", "1.0.0", "v1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = Ensure(root, fileSource(t, "gh", "1.1.0", "v2")); err != nil {
		t.Fatal(err)
	}
	// Root-owned leftovers inside the oldest version cannot be removed.
	locked := filepath.Join(root, "gh", old.Directory, "locked")
	if err = os.MkdirAll(filepath.Join(locked, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) })
	e, err := Ensure(root, fileSource(t, "gh", "1.2.0", "v3"))
	if err != nil {
		t.Fatalf("cleanup failure failed publish: %v", err)
	}
	if !strings.Contains(e.Warning, "cannot remove old gh versions") {
		t.Fatalf("warning = %q", e.Warning)
	}
	if current, _ := os.Readlink(filepath.Join(root, "gh", Current)); current != e.Directory {
		t.Fatalf("current = %q, want %s", current, e.Directory)
	}
}

func TestActivateUnchangedCurrentCleansStagingDebris(t *testing.T) {
	root := t.TempDir()
	prev, err := Ensure(root, fileSource(t, "gh", "1.0.0", "v1"))
	if err != nil {
		t.Fatal(err)
	}
	s := fileSource(t, "gh", "1.1.0", "v2")
	e, err := Ensure(root, s)
	if err != nil {
		t.Fatal(err)
	}
	// Corrupt the current version and leave debris from an interrupted run.
	if err = os.Remove(filepath.Join(root, "gh", e.Directory, metadataName)); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{".tmp-stale", ".current-stale"} {
		if err = os.Mkdir(filepath.Join(root, "gh", n), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if e, err = Ensure(root, s); err != nil || e.Warning != "" {
		t.Fatalf("rebuild: %+v %v", e, err)
	}
	if _, ok := CurrentEntry(root, "gh"); !ok {
		t.Fatal("rebuilt current incomplete")
	}
	entries, _ := os.ReadDir(filepath.Join(root, "gh"))
	var names []string
	for _, d := range entries {
		names = append(names, d.Name())
	}
	got := strings.Join(names, ",")
	if strings.Contains(got, "-stale") || !strings.Contains(got, prev.Directory) {
		t.Fatalf("retained %s", got)
	}
}
