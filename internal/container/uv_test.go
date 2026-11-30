//go:build linux

package container

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
)

func TestUVCreateGrantAndSnapshotRevocation(t *testing.T) {
	stubContainerMode(t, true, nil)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	py := "/home/test/.local/share/uv/python"
	opts := createOpts{Name: "uv", Root: "/ws", Home: "/home/test", ImageTag: "base", SnapshotID: "snapshot", Grant: grants.Grant{UV: true}}
	if _, e := createArgs(opts); e == nil {
		t.Fatal("unresolved host python dir accepted")
	}
	opts.UVPython = py
	args, e := createArgs(opts)
	if e != nil {
		t.Fatal(e)
	}
	text := strings.Join(args, "\x00")
	if !strings.Contains(text, uvcache.MountSpec()) || !strings.Contains(text, uvcache.Label+"=true") ||
		!strings.Contains(text, "--mount\x00type=bind,src="+py+",dst="+py+",readonly") || !strings.Contains(text, "--label\x00"+uvcache.PythonLabel+"="+py) {
		t.Fatal(text)
	}
	// uv's default directory for the container HOME: the variable is cleared.
	if !strings.Contains(text, "--env\x00UV_PYTHON_INSTALL_DIR\x00") || strings.Contains(text, "UV_PYTHON_INSTALL_DIR=") {
		t.Fatal("default python dir must clear UV_PYTHON_INSTALL_DIR", text)
	}
	// The directory depends on the launch environment and is not part of the digest.
	other := opts
	other.UVPython = "/opt/pythons"
	otherArgs, _ := createArgs(other)
	if !strings.Contains(strings.Join(otherArgs, "\x00"), LabelGrantsDigest+"="+grants.Digest(opts.Grant)) || !strings.Contains(text, LabelGrantsDigest+"="+grants.Digest(opts.Grant)) {
		t.Fatal("grant digest changed with host python dir")
	}
	if o := strings.Join(otherArgs, "\x00"); !strings.Contains(o, "-e\x00UV_PYTHON_INSTALL_DIR=/opt/pythons\x00") || strings.Contains(o, "--env\x00UV_PYTHON_INSTALL_DIR\x00") {
		t.Fatal("non-default python dir must set UV_PYTHON_INSTALL_DIR", o)
	}
	other.Grant.UV = false
	if o, _ := createArgs(other); !strings.Contains(strings.Join(o, "\x00"), "--env\x00UV_PYTHON_INSTALL_DIR\x00") || strings.Contains(strings.Join(o, "\x00"), "UV_PYTHON_INSTALL_DIR=") {
		t.Fatal("revoked generation must clear UV_PYTHON_INSTALL_DIR", o)
	}
	if env := withoutClearedEnv([]string{"UV_PYTHON_INSTALL_DIR=/host/py", "PATH=/bin", "UV_PYTHON_INSTALL_DIRX=1"}); strings.Join(env, " ") != "PATH=/bin UV_PYTHON_INSTALL_DIRX=1" {
		t.Fatal("host UV_PYTHON_INSTALL_DIR must not reach docker create", env)
	}
	opts.Grant.UV = false
	args, e = createArgs(opts)
	if e != nil {
		t.Fatal(e)
	}
	text = strings.Join(args, "\x00")
	if strings.Contains(text, uvcache.GuestRoot) || !strings.Contains(text, "--label\x00"+uvcache.Label+"=\x00") ||
		strings.Contains(text, "src="+py) || !strings.Contains(text, "--label\x00"+uvcache.PythonLabel+"=\x00") {
		t.Fatal("revocation failed", text)
	}
	for _, m := range plannedMounts(opts.Grant, "/ws", "/run/test", "/home/test") {
		if m.Destination == uvcache.GuestRoot {
			t.Fatal("revoked mount retained")
		}
	}
	opts.Grant.UV = true
	found := false
	for _, m := range plannedMounts(opts.Grant, "/ws", "/run/test", "/home/test") {
		if m == uvCacheMount() {
			found = true
		}
	}
	if !found {
		t.Fatal("missing planned uv mount")
	}
	stubContainerMode(t, false, nil)
	_, e = createArgs(opts)
	var configErr *ProxyConfigError
	if !errors.As(e, &configErr) {
		t.Fatalf("rootful must be configuration error: %v", e)
	}
}
func TestUVInspectMountValidation(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	spec := map[string]any{"Type": "bind", "Source": paths.UVCacheMountDir(), "Target": uvcache.GuestRoot, "ReadOnly": true, "BindOptions": map[string]any{"Propagation": "rslave", "ReadOnlyNonRecursive": true}}
	inspect := func() bool {
		b, _ := json.Marshal([]any{map[string]any{"HostConfig": map[string]any{"Mounts": []any{spec}}}})
		infos, e := decodeContainerInspect(b)
		if e != nil {
			t.Fatal(e)
		}
		return infos[0].UVCacheMountValid
	}
	if !inspect() {
		t.Fatal("valid bind rejected")
	}
	spec["ReadOnly"] = false
	if inspect() {
		t.Fatal("writable parent accepted")
	}
	spec["ReadOnly"] = true
	spec["BindOptions"] = map[string]any{"Propagation": "rprivate", "ReadOnlyNonRecursive": true}
	if inspect() {
		t.Fatal("unpropagated bind accepted")
	}
	spec["BindOptions"] = map[string]any{"Propagation": "rslave"}
	if inspect() {
		t.Fatal("readonly FUSE child accepted")
	}
	spec["Source"] = "/wrong"
	if inspect() {
		t.Fatal("wrong source accepted")
	}
}
func TestUVGrantChangesRequireRecreate(t *testing.T) {
	root, _, c := unifiedFixture(t)
	// uv = true requires Linux rootless Docker and a host uv; the grant is
	// otherwise invalid.
	stubContainerMode(t, true, nil)
	bin := t.TempDir()
	if e := os.WriteFile(filepath.Join(bin, "uv"), []byte("#!/bin/sh\n"), 0o755); e != nil {
		t.Fatal(e)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	file := grants.FilePath(root, "default")
	if e := os.MkdirAll(filepath.Dir(file), 0o700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(file, []byte("workspace = \""+root+"\"\nuv = true\n"), 0o600); e != nil {
		t.Fatal(e)
	}
	a := EvaluateExisting(root, "default", "img:tag", c, nil)
	if !a.GrantApply {
		t.Fatalf("uv grant did not require rebuild: %+v", a)
	}
	c.Labels[LabelGrantsDigest] = grants.Digest(grants.Grant{UV: true})
	if e := os.WriteFile(file, []byte("workspace = \""+root+"\"\n"), 0o600); e != nil {
		t.Fatal(e)
	}
	a = EvaluateExisting(root, "default", "img:tag", c, nil)
	if !a.GrantApply {
		t.Fatalf("revocation did not require rebuild: %+v", a)
	}
}

func TestUVCandidateAcceptsOnlyGrantedValidatedMount(t *testing.T) {
	root, id, c := unifiedFixture(t)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	g := grants.Grant{UV: true}
	o, err := newCreateOpts(root, "default", id, c.Image, c.Labels[LabelImageDigest], c.Name, c.Generation(), c.Version(), "", c.SnapshotImage(), g)
	if err != nil {
		t.Fatal(err)
	}
	o.BaseImage = c.Labels[LabelImage]
	o.BaseDigest = c.Labels[LabelImageDigest]
	c.Labels[LabelGrantsDigest] = grants.Digest(g)
	c.Labels[uvcache.Label] = "true"
	c.UVCacheMountValid = true
	c.HostMounts = append(c.HostMounts, homes.Mount{Type: "bind", Source: paths.UVCacheMountDir(), Target: uvcache.GuestRoot, ReadOnly: true})
	py := filepath.Join(t.TempDir(), "python")
	if err = validateCandidate(*c, o); err == nil {
		t.Fatal("candidate without host python label accepted")
	}
	c.Labels[uvcache.PythonLabel] = py
	if err = validateCandidate(*c, o); err == nil {
		t.Fatal("candidate without host python mount accepted")
	}
	c.HostMounts = append(c.HostMounts, homes.Mount{Type: "bind", Source: py, Target: py})
	if err = validateCandidate(*c, o); err == nil {
		t.Fatal("writable host python mount accepted")
	}
	c.HostMounts[len(c.HostMounts)-1].ReadOnly = true
	// A retry adopts the label; a resolved directory must match it.
	if err = validateCandidate(*c, o); err != nil {
		t.Fatal("valid uv candidate rejected:", err)
	}
	o.UVPython = "/elsewhere"
	if err = validateCandidate(*c, o); err == nil {
		t.Fatal("candidate recording another python dir accepted")
	}
	o.UVPython = py
	if err = validateCandidate(*c, o); err != nil {
		t.Fatal("valid uv candidate rejected:", err)
	}
	delete(c.Labels, uvcache.PythonLabel)
	c.HostMounts = c.HostMounts[:len(c.HostMounts)-1]
	c.UVCacheMountValid = false
	if err = validateCandidate(*c, o); err == nil {
		t.Fatal("invalid uv propagation accepted")
	}
	c.UVCacheMountValid = true
	o.Grant.UV = false
	if err = validateCandidate(*c, o); err == nil {
		t.Fatal("ungranted snapshot uv label accepted")
	}
	c.Labels[uvcache.Label] = ""
	if err = validateCandidate(*c, o); err == nil {
		t.Fatal("ungranted snapshot mount accepted")
	}
}

func TestUVRefreshRefusesRetainedUnavailableView(t *testing.T) {
	for _, retained := range []bool{false, true} {
		name := "unmounted"
		if retained {
			name = "retained"
		}
		t.Run(name, func(t *testing.T) {
			h := t.TempDir()
			for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_DIRS", "PATH"} {
				t.Setenv(key, filepath.Join(h, key))
			}
			previous := ensureUVCache
			t.Cleanup(func() { ensureUVCache = previous })
			ensureUVCache = func(...*hostinput.Reader) uvcache.State {
				return uvcache.State{MountRetained: retained, Reason: "fixture lower unavailable"}
			}
			c := Info{Name: "uv-refresh-test", Labels: map[string]string{uvcache.Label: "true"}}
			_, report, err := refreshRuntime(c, false)
			if retained {
				if err == nil || !strings.Contains(err.Error(), "cannot invalidate previous cache view") {
					t.Fatalf("retained view allowed: %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(filepath.Join(paths.RunDir(c.Name), "config", "uv.toml"))
				if err != nil || !strings.Contains(string(b), uvcache.GuestMerged) {
					t.Fatalf("fixed cache config lost: %s %v", b, err)
				}
			}
			if len(report.Warnings) == 0 || !strings.Contains(strings.Join(report.Warnings, "\n"), uvcache.WarningPrefix) {
				t.Fatalf("missing unavailable warning: %+v", report)
			}
			// An ungranted container must not acquire this failure mode.
			c.Labels[uvcache.Label] = ""
			ensureUVCache = func(...*hostinput.Reader) uvcache.State { t.Fatal("ungranted cache refresh"); return uvcache.State{} }
			if _, _, err := refreshRuntime(c, false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestUVRuntimeLinkRegistrationFailureKeepsHardlinkConfig(t *testing.T) {
	h := t.TempDir()
	for _, k := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_DIRS", "PATH"} {
		t.Setenv(k, filepath.Join(h, k))
	}
	cache, links := ensureUVCache, ensureUVLinks
	t.Cleanup(func() { ensureUVCache = cache; ensureUVLinks = links })
	ensureUVCache = func(...*hostinput.Reader) uvcache.State { return uvcache.State{Active: true} }
	called := false
	ensureUVLinks = func(c Info, s uvcache.State) error { called = true; return errors.New("fixture daemon unavailable") }
	c := Info{Name: "uv-link-runtime", State: "running", Labels: map[string]string{uvcache.Label: "true"}}
	_, r, e := refreshRuntime(c, false)
	if e != nil || !called || !strings.Contains(strings.Join(r.Warnings, "\n"), "uv-link-unavailable:") {
		t.Fatal(called, r, e)
	}
	b, e := os.ReadFile(filepath.Join(paths.RunDir(c.Name), "config", "uv.toml"))
	if e != nil || !strings.Contains(string(b), `link-mode = "hardlink"`) {
		t.Fatalf("%s %v", b, e)
	}
	c.Labels[uvcache.Label] = ""
	called = false
	if _, _, e = refreshRuntime(c, false); e != nil || called {
		t.Fatal(called, e)
	}
}
func TestParseContainerIDMaps(t *testing.T) {
	ranges, e := parseIDRanges([]byte("0 1000 1\n1 100000 65536\n"))
	if e != nil || len(ranges) != 2 || ranges[1].Start != 100000 {
		t.Fatal(ranges, e)
	}
	for _, s := range []string{"", "0 1", "0 -1 1", "0 4294967295 2", "0 1 0"} {
		if _, e := parseIDRanges([]byte(s)); e == nil {
			t.Fatalf("accepted %q", s)
		}
	}
}

func TestUVLinkRegistrationUsesHostProcAndMountMappings(t *testing.T) {
	home, proc := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	fakeDocker(t, `#!/bin/sh
case "$1" in
 inspect) echo 12345 ;;
 volume) echo /host-volume ;;
 *) exit 99 ;;
esac
`)
	old := openContainerProc
	t.Cleanup(func() { openContainerProc = old })
	openContainerProc = func(p string) (*os.Root, error) {
		if p != "/proc/12345" {
			t.Fatalf("wrong host proc path %s", p)
		}
		return os.OpenRoot(proc)
	}
	os.WriteFile(filepath.Join(proc, "uid_map"), []byte(fmt.Sprintf("0 %d 1\n1 100000 65536\n", os.Getuid())), 0600)
	os.WriteFile(filepath.Join(proc, "gid_map"), []byte(fmt.Sprintf("0 %d 1\n1 200000 65536\n", os.Getgid())), 0600)
	id := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	c := Info{Name: "uv-maps", ID: "container-id", Labels: map[string]string{LabelWorkspace: "/ws", LabelWorkspaceID: id}, HostMounts: []homes.Mount{{Type: "volume", Source: homes.VolumeName, Target: home, Subpath: homes.HomeRel(id)}}, live: []LiveMount{
		{Type: "bind", Source: "/ws", Destination: "/ws", Mode: "rw"},
		{Type: "bind", Source: "/grant", Destination: "/grant", Mode: "rw"},
		{Type: "bind", Source: "/ro", Destination: "/ro", Mode: "ro"},
		{Type: "tmpfs", Destination: "/ws/nested", Mode: "rw"},
		{Type: "volume", Source: homes.VolumeName, Destination: home, Mode: "rw"},
	}}
	r, e := linkRegistration(c, uvcache.State{Lower: "/lower", LowerID: "0123456789abcdef"})
	if e != nil || len(r.Targets) != 3 || len(r.Excluded) != 2 || r.ContainerID != c.ID {
		t.Fatal(r, e)
	}
	found := false
	for _, m := range r.Targets {
		if m.Guest == home {
			found = m.Host == filepath.Join("/host-volume", homes.HomeRel(id))
		}
	}
	if !found {
		t.Fatal("HOME subpath mapping missing", r.Targets)
	}
	// The endpoint publishes uv-link.sock in the directory the container sees
	// at /run/agentbox: the run root for whole-directory mounts, rw/ for split.
	if r.RunDir != c.RunDir() {
		t.Fatalf("legacy registration dir %s, want run root %s", r.RunDir, c.RunDir())
	}
	split := c
	split.Labels = map[string]string{LabelWorkspace: "/ws", LabelWorkspaceID: id, LabelRunLayout: RunLayoutSplit}
	if r, e = linkRegistration(split, uvcache.State{Lower: "/lower", LowerID: "0123456789abcdef"}); e != nil || r.RunDir != paths.RunRWDir(split.RunDir()) {
		t.Fatalf("split registration dir %s (%v), want %s", r.RunDir, e, paths.RunRWDir(split.RunDir()))
	}
	// A broad initial-namespace map must never be accepted as rootless credentials.
	os.WriteFile(filepath.Join(proc, "uid_map"), []byte("0 0 4294967295\n"), 0600)
	if _, e := linkRegistration(c, uvcache.State{}); e == nil {
		t.Fatal("foreign host namespace accepted")
	}
}

func stubUVPython(t *testing.T, dir string, err error) {
	t.Helper()
	old := resolveUVPython
	t.Cleanup(func() { resolveUVPython = old })
	resolveUVPython = func() (string, error) { return dir, err }
}

func TestUVPythonPrepareCreatesAndRejectsOverlap(t *testing.T) {
	home := t.TempDir()
	py := filepath.Join(home, ".local", "share", "uv", "python")
	stubUVPython(t, py, nil)
	o := createOpts{Root: "/ws", RunDir: "/state/run/x", Home: home, Grant: grants.Grant{UV: true}}
	if err := prepareUVPython(&o); err != nil || o.UVPython != py {
		t.Fatal(o.UVPython, err)
	}
	if fi, err := os.Stat(py); err != nil || !fi.IsDir() {
		t.Fatal("host python dir not created", err)
	}
	for _, bad := range []string{"/ws/.venv-python", home, filepath.Join(home, ".codex")} {
		o = createOpts{Root: "/ws", RunDir: "/state/run/x", Home: home, Grant: grants.Grant{UV: true}}
		stubUVPython(t, bad, nil)
		if err := prepareUVPython(&o); err == nil {
			t.Fatalf("overlapping python dir %s accepted", bad)
		}
	}
	stubUVPython(t, "", errors.New("host uv not found"))
	o = createOpts{Root: "/ws", Home: home, Grant: grants.Grant{UV: true}}
	if err := prepareUVPython(&o); err == nil || !strings.Contains(err.Error(), "host uv not found") {
		t.Fatal(err)
	}
	o = createOpts{Root: "/ws", Home: home, UVPython: "/stale"}
	if err := prepareUVPython(&o); err != nil || o.UVPython != "" {
		t.Fatal("ungranted generation kept a python dir", o.UVPython, err)
	}
}

func TestUVPythonFindingsAndExpectedMount(t *testing.T) {
	root, _, c := unifiedFixture(t)
	py := filepath.Join(t.TempDir(), "python")
	os.MkdirAll(py, 0o755)
	file := grants.FilePath(root, "default")
	os.MkdirAll(filepath.Dir(file), 0o700)
	os.WriteFile(file, []byte("workspace = \""+root+"\"\nuv = true\n"), 0o600)
	g := grants.Grant{UV: true}
	c.Labels[LabelGrantsDigest] = grants.Digest(g)
	c.Labels[uvcache.Label] = "true"
	c.UVCacheMountValid = true
	c.HostMounts = append(c.HostMounts, homes.Mount{Type: "bind", Source: paths.UVCacheMountDir(), Target: uvcache.GuestRoot, ReadOnly: true})
	c.live = append(c.live, uvCacheMount())

	stubUVPython(t, py, nil)
	f := UVPythonFindings(*c)
	if len(f) != 1 || f[0].Blocked || !strings.Contains(f[0].Message, "agentbox grant apply") {
		t.Fatalf("container without label: %+v", f)
	}
	c.Labels[uvcache.PythonLabel] = py
	c.HostMounts = append(c.HostMounts, homes.Mount{Type: "bind", Source: py, Target: py, ReadOnly: true})
	c.live = append(c.live, LiveMount{Type: "bind", Source: py, Destination: py, Mode: "ro"})
	// py is not uv's default for the container HOME: a container without the
	// variable (created before agentbox set it) is told to rebuild.
	if f = UVPythonFindings(*c); len(f) != 1 || f[0].Blocked || !strings.Contains(f[0].Message, "UV_PYTHON_INSTALL_DIR") || !strings.Contains(f[0].Message, "agentbox grant apply") {
		t.Fatalf("non-default dir without env: %+v", f)
	}
	_, home, err := platform.HostUser()
	if err != nil {
		t.Fatal(err)
	}
	c.Env = append(c.Env, "HOME="+home, "UV_PYTHON_INSTALL_DIR="+py)
	if f = UVPythonFindings(*c); len(f) != 0 {
		t.Fatalf("matching dir: %+v", f)
	}
	if a := EvaluateExisting(root, "default", "img:tag", c, nil); a.GrantApply {
		t.Fatalf("recorded python mount forced recreate: %+v", a)
	}
	// A changed host value is only a grant apply suggestion, never an implicit replacement.
	stubUVPython(t, "/opt/other", nil)
	if f = UVPythonFindings(*c); len(f) != 1 || f[0].Blocked || !strings.Contains(f[0].Message, "/opt/other") || !strings.Contains(f[0].Message, "agentbox grant apply") {
		t.Fatalf("mismatch: %+v", f)
	}
	if a := EvaluateExisting(root, "default", "img:tag", c, nil); a.GrantApply {
		t.Fatalf("host python dir change forced recreate: %+v", a)
	}
	if !newUVPythonMount(*c, g) {
		t.Fatal("changed host python dir not checked for shadowing")
	}
	stubUVPython(t, py, nil)
	if newUVPythonMount(*c, g) {
		t.Fatal("unchanged host python dir rechecked")
	}
	os.RemoveAll(py)
	f = UVPythonFindings(*c)
	if len(f) == 0 || !f[0].Blocked || !strings.Contains(f[0].Message, "agentbox grant apply") {
		t.Fatalf("missing source: %+v", f)
	}
	h := t.TempDir()
	for _, k := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_CONFIG_DIRS", "PATH"} {
		t.Setenv(k, filepath.Join(h, k))
	}
	if _, _, err := refreshRuntime(*c, false); err == nil || !strings.Contains(err.Error(), "agentbox grant apply") {
		t.Fatalf("managed call with missing python dir: %v", err)
	}
	if UVPythonNonDefault(Info{Labels: map[string]string{uvcache.Label: "true", uvcache.PythonLabel: "/h/.local/share/uv/python"}, Env: []string{"HOME=/h"}}) {
		t.Fatal("default dir reported as non-default")
	}
	if !UVPythonNonDefault(Info{Labels: map[string]string{uvcache.Label: "true", uvcache.PythonLabel: "/opt/py"}, Env: []string{"HOME=/h"}}) {
		t.Fatal("non-default dir not reported")
	}
	stale := Info{Labels: map[string]string{uvcache.Label: "true", uvcache.PythonLabel: "/h/.local/share/uv/python"}, Env: []string{"HOME=/h", "UV_PYTHON_INSTALL_DIR=/opt/py"}}
	if f := uvPythonEnvFinding(stale, "/h/.local/share/uv/python"); len(f) != 1 || !strings.Contains(f[0].Message, "agentbox grant apply") {
		t.Fatalf("stale UV_PYTHON_INSTALL_DIR with default dir: %+v", f)
	}
	stale.Env = []string{"HOME=/h"}
	if f := uvPythonEnvFinding(stale, "/h/.local/share/uv/python"); len(f) != 0 {
		t.Fatalf("default dir without env: %+v", f)
	}
}

func TestUVPythonShadowCheck(t *testing.T) {
	home := t.TempDir()
	py := filepath.Join(home, ".local", "share", "uv", "python")
	stubUVPython(t, py, nil)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	old := []LiveMount{{Type: "volume", Source: homes.VolumeName, Destination: home}}
	conflicts, err := CheckShadow(old, grants.Grant{UV: true}, "/ws", "/run/x", home, func(p string) (bool, error) { return p == py, nil })
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range conflicts {
		if c.Path == py {
			found = !isUnsafeShadow(c)
		}
	}
	if !found {
		t.Fatalf("container interpreters hidden without a soft conflict: %+v", conflicts)
	}
	old = append(old, LiveMount{Type: "bind", Source: py, Destination: py, Mode: "ro"})
	conflicts, _ = CheckShadow(old, grants.Grant{UV: true}, "/ws", "/run/x", home, func(p string) (bool, error) { return p == py, nil })
	for _, c := range conflicts {
		if c.Path == py {
			t.Fatal("unchanged python mount reported", c)
		}
	}
}
