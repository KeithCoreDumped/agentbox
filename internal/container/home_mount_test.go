//go:build darwin || linux

package container

import (
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestHomeMountTargets(t *testing.T) {
	o := createOpts{
		Home: "/home/u",
		Root: "/home/u/src/ws",
		Grant: grants.Grant{UV: true, Mounts: []grants.Mount{
			{Path: "/home/u/abx-px1/sub"},
			{Path: "/opt/data"},
			{Path: "/home/u/abx-px1/sub"},
			{Path: "/home/user2/x"},
		}},
		Conda:    &pkgcfg.CondaInfo{Mounts: []pkgcfg.MountIdentity{{Path: "/home/u/miniconda3"}}},
		UVPython: "/home/u/.local/share/uv/python",
	}
	got := homeMountTargets(o)
	want := []string{"src/ws", "abx-px1/sub", "miniconda3", ".local/share/uv/python"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("homeMountTargets = %q, want %q", got, want)
	}
	o.Root = "/srv/ws"
	o.Grant = grants.Grant{}
	o.Conda = nil
	if got := homeMountTargets(o); len(got) != 0 {
		t.Fatalf("no HOME targets = %q", got)
	}
}

// The script runs unchanged in a local sh against a stand-in HOME.
func TestHomeMountPointScript(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, "existing"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", homeMountPointScript, "sh", home,
		"abx-px1/sub", "with space/*/x", "link/inner", "file/inner", "existing/new")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	for _, rel := range []string{"abx-px1", "abx-px1/sub", "with space", "with space/*", "with space/*/x", "existing/new"} {
		fi, err := os.Lstat(filepath.Join(home, rel))
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o755 {
			t.Fatalf("%s: %v %v", rel, fi, err)
		}
	}
	if fi, _ := os.Stat(filepath.Join(home, "existing")); fi.Mode().Perm() != 0o700 {
		t.Fatalf("existing dir mode changed: %v", fi.Mode())
	}
	if _, err := os.Lstat(filepath.Join(outside, "inner")); !os.IsNotExist(err) {
		t.Fatalf("script followed a symlink: %v", err)
	}
}

func TestEnsurePreparesHomeMountPointsBeforeCreate(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	home, err := workspace.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	fakeReaper(t)
	root := filepath.Join(home, "src", "ws")
	grantDir := filepath.Join(home, "abx-px1", "sub")
	for _, d := range []string{root, grantDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	gpath := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(gpath), 0o700); err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + root + "\"\n\n[[mount]]\npath = \"" + grantDir + "\"\n"
	if err := os.WriteFile(gpath, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	calls := string(data)
	cu, _ := containerUser()
	prefix := "run --rm --network none --user " + cu + " --mount type=volume,src=" + homes.VolumeName + ",dst=" + homes.GuestRoot + " --entrypoint sh img:tag -c "
	at := strings.Index(calls, prefix+"set -f")
	suffix := " sh " + path.Join(homes.GuestRoot, homes.HomeRel(id)) + " src/ws abx-px1/sub\n"
	end := strings.Index(calls, suffix)
	create := strings.Index(calls, "\ncreate ")
	if at < 0 || end < at || create < end {
		t.Fatalf("mount points must be prepared as the container user before create:\n%s", calls)
	}
}

func TestRemoveHomeRunsHelperAsRoot(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := workspace.ID("/ws", "default")
	fakeDocker(t, ensureStub())
	if err := RemoveHome("img:tag", id); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	want := "run --rm --user 0 -e HOME=/tmp"
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "--home-rm") {
			if !strings.HasPrefix(line, want) || !strings.HasSuffix(line, "img:tag "+GuestExecBin+" --home-rm "+homes.GuestRoot+" "+id) {
				t.Fatalf("home-rm call = %q, want prefix %q", line, want)
			}
			return
		}
	}
	t.Fatalf("no --home-rm call:\n%s", data)
}

func TestRunHomeHelperErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		name, stderr, want, notWant string
	}{
		{"unknown subcommand", "agentbox-exec: usage: agentbox-exec -- CMD [ARGS...] | agentbox-exec --kill EXEC-ID", "does not support HOME volume helpers", ""},
		{"helper error", "agentbox-exec: --home-rm: unlinkat /agentbox-homes/homes/x/home/abx-px1/sub: permission denied", "--home-rm: unlinkat /agentbox-homes/homes/x/home/abx-px1/sub: permission denied", "image pull"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeDocker(t, "#!/bin/sh\nprintf '%s\\n' '"+tc.stderr+"' >&2\nexit 90\n")
			_, err := runHomeHelper("img:tag", nil, []string{GuestExecBin, "--home-rm", homes.GuestRoot, "x"}, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) || (tc.notWant != "" && strings.Contains(err.Error(), tc.notWant)) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// A real unlinkat failure inside HOME (e.g. a read-only bind mount)
// reaches the user with the 12-char ID only, plus the failing path and
// cause.
func TestRemoveHomeErrorShowsShortID(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := workspace.ID("/ws", "default")
	full := homes.GuestRoot + "/homes/" + id + "/home/zz/stuck"
	stub := strings.Replace(ensureStub(), `case " $* " in *" --home-stat "*)`,
		`case " $* " in *" --home-rm "*) echo "agentbox-exec: --home-rm: unlinkat `+full+`: read-only file system" >&2; exit 90 ;; *" --home-stat "*)`, 1)
	fakeDocker(t, stub)
	err := RemoveHome("img:tag", id)
	if err == nil || strings.Contains(err.Error(), id) ||
		!strings.Contains(err.Error(), "--home-rm: unlinkat "+homes.GuestRoot+"/homes/"+id[:12]+"/home/zz/stuck: read-only file system") {
		t.Fatalf("err = %v", err)
	}
}

// Reading the HOME volume never pulls: a missing helper image fails
// before `docker run` with one line naming the image and the fix.
func TestHomeReadsRefuseMissingImage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stub := strings.Replace(ensureStub(), "  image)\n    echo \"$@\" >> \"$dir/calls\"\n",
		"  image)\n    echo \"$@\" >> \"$dir/calls\"\n    if [ \"$2\" = inspect ] && [ \"$3\" = img:gone ]; then echo \"Error: No such image: img:gone\" >&2; exit 1; fi\n", 1)
	fakeDocker(t, stub)
	want := "image img:gone is not present locally; run `agentbox upgrade` to pull it"
	if _, err := ListHomeEntries("img:gone"); err == nil || err.Error() != want {
		t.Fatalf("ListHomeEntries err = %v", err)
	}
	if err := ExportHome("img:gone", workspace.ID("/ws", "default"), io.Discard); err == nil || err.Error() != want {
		t.Fatalf("ExportHome err = %v", err)
	}
	if err := BackupVolume("img:gone", io.Discard); err == nil || err.Error() != want {
		t.Fatalf("BackupVolume err = %v", err)
	}
	data, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if !strings.Contains(string(data), "image inspect img:gone") || strings.Contains(string(data), "run ") {
		t.Fatalf("docker calls for a missing image:\n%s", data)
	}
}
