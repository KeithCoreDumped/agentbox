package grants

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

const testWorkspace = "/home/alice/src/fpga-proj"

func TestLoadMissingFileIsEmpty(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	g, err := Load(testWorkspace, "default")
	if err != nil {
		t.Fatal(err)
	}
	if !g.Empty() {
		t.Fatalf("missing file: %+v", g)
	}
	if Digest(g) != EmptyDigest() {
		t.Fatal("empty grant digest drifted")
	}
}

func TestFilePathUsesProjectAndShortHash(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	got := FilePath(testWorkspace, "default")
	want := filepath.Join(paths.WorkspacesConfigDir(),
		workspace.Project(testWorkspace)+"-"+workspace.ShortID(testWorkspace, "default")+".toml")
	if got != want {
		t.Fatalf("FilePath = %q, want %q", got, want)
	}
}

func TestParseWorkspaceMismatch(t *testing.T) {
	_, err := Parse([]byte("workspace = \"/other\"\n"), testWorkspace)
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseNonCanonicalSource(t *testing.T) {
	dir := mountFixture(t)
	link := dir + "-link"
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
	doc := "workspace = \"" + testWorkspace + "\"\n\n[[mount]]\npath = \"" + link + "\"\n"
	_, err := Parse([]byte(doc), testWorkspace)
	if err == nil || !strings.Contains(err.Error(), "not canonical") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), dir) {
		t.Fatalf("error should name the canonical path: %v", err)
	}
}

func TestParseRejectsSources(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		path string
		want string
	}{
		{"/", "path is /"},
	}
	// macOS /etc is a symlink to /private/etc and fails canonicalization first.
	if canon, err := workspace.Canonicalize("/etc"); err == nil && canon == "/etc" {
		cases = append(cases, struct {
			path string
			want string
		}{"/etc", "depth is less than 2"})
	}
	if fi, err := os.Stat("/usr"); err == nil && fi.IsDir() {
		cases = append(cases, struct {
			path string
			want string
		}{"/usr", "depth is less than 2"})
	}
	if fi, err := os.Lstat("/etc/passwd"); err == nil && fi.Mode().IsRegular() {
		if canon, err := workspace.Canonicalize("/etc/passwd"); err == nil && canon == "/etc/passwd" {
			cases = append(cases, struct {
				path string
				want string
			}{"/etc/passwd", "under /etc"})
		}
	}
	canonHome := home
	if h, err := workspace.Canonicalize(home); err == nil {
		canonHome = h
	}
	cases = append(cases, struct {
		path string
		want string
	}{canonHome, "not allowed"})

	for _, tc := range cases {
		if _, err := os.Lstat(tc.path); err != nil {
			continue
		}
		doc := "workspace = \"" + testWorkspace + "\"\n\n[[mount]]\npath = \"" + tc.path + "\"\n"
		_, err := Parse([]byte(doc), testWorkspace)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("path %s: err = %v, want %q", tc.path, err, tc.want)
		}
	}
}

func TestRejectedHomeNamesIncludesGrok(t *testing.T) {
	for _, name := range rejectedHomeNames {
		if name == ".grok" {
			return
		}
	}
	t.Fatal("rejectedHomeNames missing .grok")
}

func TestParseRejectsAgyHomeDirectories(t *testing.T) {
	ancestor := mountFixture(t)
	home := filepath.Join(ancestor, "home")
	oldHostHome := hostHome
	hostHome = func() (string, error) { return home, nil }
	t.Cleanup(func() { hostHome = oldHostHome })
	for _, dir := range []string{".gemini", ".agy-powerline"} {
		base := filepath.Join(home, dir)
		child := filepath.Join(base, "antigravity-cli")
		if err := os.MkdirAll(child, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{base, child} {
			doc := "workspace = \"" + testWorkspace + "\"\n\n[[mount]]\npath = \"" + p + "\"\n"
			if _, err := Parse([]byte(doc), testWorkspace); err == nil || !strings.Contains(err.Error(), "~/"+dir) {
				t.Errorf("Parse(%q) error = %v, want ~/%s rejection", p, err, dir)
			}
		}
	}
}

func TestParseRejectsHomeSubdir(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	canonHome := home
	if h, err := workspace.Canonicalize(home); err == nil {
		canonHome = h
	}
	ssh := filepath.Join(canonHome, ".ssh")
	if fi, err := os.Lstat(ssh); err != nil || !fi.IsDir() {
		t.Skip("no ~/.ssh directory")
	}
	ssh, err = workspace.Canonicalize(ssh)
	if err != nil {
		t.Skip(err)
	}
	doc := "workspace = \"" + testWorkspace + "\"\n\n[[mount]]\npath = \"" + ssh + "\"\n"
	_, err = Parse([]byte(doc), testWorkspace)
	if err == nil || !strings.Contains(err.Error(), "~/.ssh") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseRejectsWorkspaceOverlap(t *testing.T) {
	root := mountFixture(t)
	inside := filepath.Join(root, "src")
	if err := os.Mkdir(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	inside, err := workspace.Canonicalize(inside)
	if err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + root + "\"\n\n[[mount]]\npath = \"" + inside + "\"\n"
	_, err = Parse([]byte(doc), root)
	if err == nil || !strings.Contains(err.Error(), "overlaps the workspace") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseRejectsReservedTargets(t *testing.T) {
	dir := mountFixture(t)
	doc := "workspace = \"" + testWorkspace + "\"\n\n[[mount]]\npath = \"" + dir + "\"\n"
	g, err := Parse([]byte(doc), testWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Mounts) != 1 || g.Mounts[0].Mode != MountModeRO {
		t.Fatalf("got %+v", g)
	}
}

func TestParseHomeMountRelationships(t *testing.T) {
	ancestor := mountFixture(t)
	home := filepath.Join(ancestor, "home")
	child := filepath.Join(home, "toolchain")
	sibling := filepath.Join(ancestor, "sibling")
	for _, dir := range []string{child, sibling, filepath.Join(home, ".local/share/claude/versions"), filepath.Join(home, ".local/share/uv"), filepath.Join(home, ".claude/x")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	oldHostHome := hostHome
	hostHome = func() (string, error) { return home, nil }
	t.Cleanup(func() { hostHome = oldHostHome })
	const reserved = "covers CLI state or a tool update directory"
	for _, tc := range []struct {
		name, path string
		wantErr    string
	}{
		{"ancestor", ancestor, "overlaps reserved path " + home},
		{"home", home, "path is the home directory"},
		{"inside home", child, ""},
		{"sibling", sibling, ""},
		{"local", filepath.Join(home, ".local"), reserved},
		{"local share", filepath.Join(home, ".local/share"), reserved},
		{"claude update dir", filepath.Join(home, ".local/share/claude"), reserved},
		{"below claude update dir", filepath.Join(home, ".local/share/claude/versions"), reserved},
		{"claude json", filepath.Join(home, ".claude.json"), reserved},
		{"claude state", filepath.Join(home, ".claude/x"), "~/.claude"},
		{"uv data", filepath.Join(home, ".local/share/uv"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := "workspace = \"" + testWorkspace + "\"\n\n[[mount]]\npath = \"" + tc.path + "\"\n"
			g, err := Parse([]byte(doc), testWorkspace)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Parse(%q) error = %v, want %q", tc.path, err, tc.wantErr)
				}
				return
			}
			if err != nil || len(g.Mounts) != 1 || g.Mounts[0].Path != tc.path {
				t.Fatalf("Parse(%q) = %+v, %v", tc.path, g, err)
			}
		})
	}
}

func TestParseRejectsAncestorMounts(t *testing.T) {
	parent := mountFixture(t)
	child := filepath.Join(parent, "nested")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatal(err)
	}
	child, err := workspace.Canonicalize(child)
	if err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + testWorkspace + "\"\n\n" +
		"[[mount]]\npath = \"" + parent + "\"\n\n" +
		"[[mount]]\npath = \"" + child + "\"\n"
	_, err = Parse([]byte(doc), testWorkspace)
	if err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseRejectsNonFileSource(t *testing.T) {
	dir := mountFixture(t)
	sock := filepath.Join(dir, "x.sock")
	if err := syscall.Mkfifo(sock, 0o644); err != nil {
		t.Fatal(err)
	}
	fifo, err := workspace.Canonicalize(sock)
	if err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + testWorkspace + "\"\n\n[[mount]]\npath = \"" + fifo + "\"\n"
	_, err = Parse([]byte(doc), testWorkspace)
	if err == nil || !strings.Contains(err.Error(), "directory or regular file") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseRejectsDeviceOnNonLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("device grant is allowed on Linux")
	}
	doc := "workspace = \"" + testWorkspace + "\"\n\n[[device]]\npath = \"/dev/null\"\n"
	_, err := Parse([]byte(doc), testWorkspace)
	if err == nil || !strings.Contains(err.Error(), "only supported on Linux") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseDeviceOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only")
	}
	path := "/dev/null"
	canon, err := workspace.Canonicalize(path)
	if err != nil || canon != path {
		t.Skipf("/dev/null not canonical: %s, %v", canon, err)
	}
	doc := "workspace = \"" + testWorkspace + "\"\n\n[[device]]\npath = \"/dev/null\"\n"
	g, err := Parse([]byte(doc), testWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Devices) != 1 || g.Devices[0].Path != "/dev/null" {
		t.Fatalf("got %+v", g)
	}
}

func TestDigestOrderIndependent(t *testing.T) {
	a := mountFixture(t)
	b := mountFixture(t)
	if a > b {
		a, b = b, a
	}
	doc1 := "workspace = \"" + testWorkspace + "\"\n\n" +
		"[[mount]]\npath = \"" + a + "\"\nmode = \"rw\"\n\n" +
		"[[mount]]\npath = \"" + b + "\"\n"
	doc2 := "workspace = \"" + testWorkspace + "\"\n\n" +
		"[[mount]]\npath = \"" + b + "\"\n\n" +
		"[[mount]]\npath = \"" + a + "\"\nmode = \"rw\"\n"
	g1, err := Parse([]byte(doc1), testWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	g2, err := Parse([]byte(doc2), testWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if Digest(g1) != Digest(g2) {
		t.Fatalf("digest depends on file order: %s vs %s", Digest(g1), Digest(g2))
	}
	if Digest(g1) == EmptyDigest() {
		t.Fatal("non-empty grant hashed as empty")
	}
}

func TestParseRecordsMountSourceType(t *testing.T) {
	base := mountFixture(t)
	dir := filepath.Join(base, "dir")
	file := filepath.Join(base, "activation.txt")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + testWorkspace + "\"\n\n[[mount]]\npath = \"" + dir + "\"\n\n[[mount]]\npath = \"" + file + "\"\n"
	g, err := Parse([]byte(doc), testWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Mounts) != 2 || g.Mounts[0].File || !g.Mounts[1].File {
		t.Fatalf("mounts = %+v", g.Mounts)
	}
}

// The source type is host state: it must not change the digest recorded
// by existing containers nor the grants.json snapshot.
func TestMountSourceTypeKeepsDigestAndSnapshot(t *testing.T) {
	const golden = "a03156569567f91f7cb9950968f1d4768118457c35f48c9086dc00e9332ac7c3"
	g := Grant{Mounts: []Mount{{Path: "/data/b", Mode: "rw", File: true}, {Path: "/data/a", Mode: "ro"}}, Devices: []Device{{Path: "/dev/ttyUSB0", GID: 20}}}
	if got := Digest(g); got != golden {
		t.Fatalf("Digest with File = %s, want %s", got, golden)
	}
	file := filepath.Join(mountFixture(t), "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	runDir := t.TempDir()
	if err := WriteSnapshot(runDir, Grant{Mounts: []Mount{{Path: file, Mode: MountModeRO, File: true}}}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(runDir, SnapshotName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(data)), `"file`) {
		t.Fatalf("snapshot records the source type:\n%s", data)
	}
}

func TestSnapshotRoundTrip(t *testing.T) {
	dir := mountFixture(t)
	g := Grant{Workspace: testWorkspace, Mounts: []Mount{{Path: dir, Mode: MountModeRO}}}
	runDir := t.TempDir()
	if err := WriteSnapshot(runDir, g); err != nil {
		t.Fatal(err)
	}
	s, err := ReadSnapshot(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Digest != Digest(g) || len(s.Mounts) != 1 || s.Mounts[0].Path != dir {
		t.Fatalf("snapshot = %+v", s)
	}
	dev, ino, err := FileIdent(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Mounts[0].Dev != dev || s.Mounts[0].Inode != ino {
		t.Fatalf("ident = %d,%d want %d,%d", s.Mounts[0].Dev, s.Mounts[0].Inode, dev, ino)
	}
}

func TestEscapingSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "abs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", filepath.Base(outside)), filepath.Join(root, "rel")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "ok"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ok", filepath.Join(root, "inside")); err != nil {
		t.Fatal(err)
	}
	got := EscapingSymlinks(root)
	if len(got) < 2 {
		t.Fatalf("escaping = %v, want abs and rel", got)
	}
}

func TestLoadParsesGrantFile(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	dir := mountFixture(t)
	path := FilePath(testWorkspace, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + testWorkspace + "\"\n\n[[mount]]\npath = \"" + dir + "\"\nmode = \"rw\"\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := Load(testWorkspace, "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Mounts) != 1 || g.Mounts[0].Mode != MountModeRW || g.Mounts[0].Path != dir {
		t.Fatalf("got %+v", g)
	}
}

// mountFixture returns a canonical directory Docker could bind-mount.
func mountFixture(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	if dirs := platform.DockerShareableDirs(); len(dirs) > 0 {
		base = filepath.Join("/tmp", "agentbox-grant-test")
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		dir, err := os.MkdirTemp(base, "m")
		if err != nil {
			t.Fatal(err)
		}
		base = dir
	}
	canon, err := workspace.Canonicalize(base)
	if err != nil {
		t.Fatal(err)
	}
	return canon
}

func TestParseRejectsColonInPath(t *testing.T) {
	base := mountFixture(t)
	dir := filepath.Join(base, "a:b")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + testWorkspace + "\"\n\n[[mount]]\npath = \"" + dir + "\"\n"
	_, err := Parse([]byte(doc), testWorkspace)
	if err == nil || !strings.Contains(err.Error(), "must not contain ':'") {
		t.Fatalf("err = %v", err)
	}
}

func TestDigestIncludesDeviceGID(t *testing.T) {
	g1 := Grant{Devices: []Device{{Path: "/dev/ttyUSB0", GID: 20}}}
	g2 := Grant{Devices: []Device{{Path: "/dev/ttyUSB0", GID: 21}}}
	if Digest(g1) == Digest(g2) {
		t.Fatal("device gid change must change the digest")
	}
}

func TestParsePermission(t *testing.T) {
	for _, tc := range []struct {
		body, want, source string
	}{
		{"", PermissionFull, PermissionSourceDefault},
		{"permission = \"full\"\n", PermissionFull, PermissionSourceWorkspace},
		{"permission = \"ask\"\n", PermissionAsk, PermissionSourceWorkspace},
	} {
		g, err := Parse([]byte("workspace = \""+testWorkspace+"\"\n"+tc.body), testWorkspace)
		if err != nil {
			t.Fatalf("%q: %v", tc.body, err)
		}
		if p, src := g.EffectivePermission(); p != tc.want || src != tc.source {
			t.Errorf("%q: got %s/%s, want %s/%s", tc.body, p, src, tc.want, tc.source)
		}
		if Digest(g) != EmptyDigest() {
			t.Errorf("%q: permission changed the digest", tc.body)
		}
	}
	for _, bad := range []string{"permission = \"\"\n", "permission = \"bypass\"\n", "permission = true\n"} {
		if _, err := Parse([]byte("workspace = \""+testWorkspace+"\"\n"+bad), testWorkspace); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// TestLoadPermissionSkipsResourceChecks: a vanished mount source fails
// Load but not LoadPermission, so an existing container still gets the
// approval default (docs/design/grants.md §1).
func TestLoadPermissionSkipsResourceChecks(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if p, src, err := LoadPermission(testWorkspace, "default"); err != nil || p != PermissionFull || src != PermissionSourceDefault {
		t.Fatalf("missing file: %s/%s, %v", p, src, err)
	}
	path := FilePath(testWorkspace, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + testWorkspace + "\"\npermission = \"ask\"\n[[mount]]\npath = \"/nonexistent/agentbox-gone\"\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(testWorkspace, "default"); err == nil {
		t.Fatal("Load accepted a missing mount source")
	}
	if p, src, err := LoadPermission(testWorkspace, "default"); err != nil || p != PermissionAsk || src != PermissionSourceWorkspace {
		t.Fatalf("LoadPermission: %s/%s, %v", p, src, err)
	}
	if err := os.WriteFile(path, []byte("workspace = \""+testWorkspace+"\"\npermision = \"ask\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var fe *FileError
	if _, _, err := LoadPermission(testWorkspace, "default"); !errors.As(err, &fe) {
		t.Fatalf("unknown key: %v", err)
	}
}

func TestNetworkDigestCompatibility(t *testing.T) {
	if Digest(Grant{}) != Digest(Grant{Network: "default"}) {
		t.Fatal("default network changed existing digest")
	}
	if Digest(Grant{}) == Digest(Grant{Network: "proxy"}) {
		t.Fatal("proxy network did not change digest")
	}
	for _, network := range []string{"proxy", "default"} {
		g, e := Parse([]byte("workspace = \"/tmp/workspace\"\nnetwork = \""+network+"\"\n"), "/tmp/workspace")
		if e != nil || g.Network != network {
			t.Fatalf("network parse: %v", e)
		}
	}
	if _, e := Parse([]byte("workspace = \"/tmp/workspace\"\nnetwork = \"unknown\"\n"), "/tmp/workspace"); e == nil {
		t.Fatal("invalid network accepted")
	}
}

func TestWorkspaceListsDecodeWithoutMountsAndKeepDigest(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := FilePath(testWorkspace, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	base := fmt.Sprintf("workspace = %q\n", testWorkspace)
	lists := "\n[session]\nenv = [\"!HF_*\", \"LOCAL_TOKEN\"]\n[routing.host_commands]\nclaude = [\"!mcp\"]\n"
	g, err := Parse([]byte(base+lists), testWorkspace)
	if err != nil || Digest(g) != Digest(Grant{}) {
		t.Fatalf("lists changed grant digest or failed to parse: %+v %v", g, err)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	grant := base + fmt.Sprintf("[[mount]]\npath = %q\n", missing) + lists
	if err := os.WriteFile(path, []byte(grant), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(testWorkspace, "default"); err == nil {
		t.Fatal("mount validation unexpectedly succeeded")
	}
	layer, err := LoadLists(testWorkspace, "default")
	if err != nil || fmt.Sprint(layer.Session.Env) != "[!HF_* LOCAL_TOKEN]" ||
		fmt.Sprint(layer.Routing.HostCommands["claude"]) != "[!mcp]" {
		t.Fatalf("LoadLists = %+v, %v", layer, err)
	}
	for _, invalid := range []string{
		"session.env = [\"PATH\"]", "session.env_passthrough.keys = []",
		"session.codex_config.keys = [\"!tui.*\"]", "session.files = []",
		"routing.host_commands.missing = []", "routing.other = true",
		"proxy.enable = true",
	} {
		if _, err := Parse([]byte(base+invalid+"\n"), testWorkspace); err == nil {
			t.Errorf("workspace accepted %s", invalid)
		}
	}
}
