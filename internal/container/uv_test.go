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
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
)

func TestUVCreateGrantAndSnapshotRevocation(t *testing.T) {
	stubContainerMode(t, true, nil)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	opts := createOpts{Name: "uv", Root: "/ws", Home: "/home/test", ImageTag: "base", SnapshotID: "snapshot", Grant: grants.Grant{UV: true}}
	args, e := createArgs(opts)
	if e != nil {
		t.Fatal(e)
	}
	text := strings.Join(args, "\x00")
	if !strings.Contains(text, uvcache.MountSpec()) || !strings.Contains(text, uvcache.Label+"=true") {
		t.Fatal(text)
	}
	opts.Grant.UV = false
	args, e = createArgs(opts)
	if e != nil {
		t.Fatal(e)
	}
	text = strings.Join(args, "\x00")
	if strings.Contains(text, uvcache.GuestRoot) || !strings.Contains(text, "--label\x00"+uvcache.Label+"=\x00") {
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
	// uv = true requires a host uv; the grant is otherwise invalid.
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
	if !a.Recreate {
		t.Fatalf("uv grant did not require rebuild: %+v", a)
	}
	c.Labels[LabelGrantsDigest] = grants.Digest(grants.Grant{UV: true})
	if e := os.WriteFile(file, []byte("workspace = \""+root+"\"\n"), 0o600); e != nil {
		t.Fatal(e)
	}
	a = EvaluateExisting(root, "default", "img:tag", c, nil)
	if !a.Recreate {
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
	if err = validateCandidate(*c, o); err != nil {
		t.Fatal("valid uv candidate rejected:", err)
	}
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
			ensureUVCache = func() uvcache.State {
				return uvcache.State{MountRetained: retained, Reason: "fixture lower unavailable"}
			}
			c := Info{Name: "uv-refresh-test", Labels: map[string]string{uvcache.Label: "true"}}
			_, report, err := refreshRuntime(c)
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
			ensureUVCache = func() uvcache.State { t.Fatal("ungranted cache refresh"); return uvcache.State{} }
			if _, _, err := refreshRuntime(c); err != nil {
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
	ensureUVCache = func() uvcache.State { return uvcache.State{Active: true} }
	called := false
	ensureUVLinks = func(c Info, s uvcache.State) error { called = true; return errors.New("fixture daemon unavailable") }
	c := Info{Name: "uv-link-runtime", State: "running", Labels: map[string]string{uvcache.Label: "true"}}
	_, r, e := refreshRuntime(c)
	if e != nil || !called || !strings.Contains(strings.Join(r.Warnings, "\n"), "uv-link-unavailable:") {
		t.Fatal(called, r, e)
	}
	b, e := os.ReadFile(filepath.Join(paths.RunDir(c.Name), "config", "uv.toml"))
	if e != nil || !strings.Contains(string(b), `link-mode = "hardlink"`) {
		t.Fatalf("%s %v", b, e)
	}
	c.Labels[uvcache.Label] = ""
	called = false
	if _, _, e = refreshRuntime(c); e != nil || called {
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
	// A broad initial-namespace map must never be accepted as rootless credentials.
	os.WriteFile(filepath.Join(proc, "uid_map"), []byte("0 0 4294967295\n"), 0600)
	if _, e := linkRegistration(c, uvcache.State{}); e == nil {
		t.Fatal("foreign host namespace accepted")
	}
}
