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

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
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
			{Path: "/home/u/LCEDA-Pro/activation.txt", File: true},
		}},
		Conda:    &pkgcfg.CondaInfo{Mounts: []pkgcfg.MountIdentity{{Path: "/home/u/miniconda3"}}},
		UVPython: "/home/u/.local/share/uv/python",
	}
	got := homeMountTargets(o)
	want := []string{"d:src/ws", "d:abx-px1/sub", "f:LCEDA-Pro/activation.txt", "d:miniconda3", "d:.local/share/uv/python"}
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
	cmd := exec.Command("sh", "-c", homeMountPointScript, "sh", home, "/home/u",
		"d:abx-px1/sub", "d:with space/*/x", "d:link/inner", "d:existing/new")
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

// A file grant gets its parents and an empty 0644 file; an existing file
// is kept.
func TestHomeMountPointScriptFileTargets(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "kept.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", homeMountPointScript, "sh", home, "/home/u",
		"f:LCEDA-Pro/activation.txt", "f:top.txt", "f:kept.txt", "f:a b/c/d.txt")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	for _, rel := range []string{"LCEDA-Pro", "a b", "a b/c"} {
		fi, err := os.Lstat(filepath.Join(home, rel))
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o755 {
			t.Fatalf("%s: %v %v", rel, fi, err)
		}
	}
	for _, rel := range []string{"LCEDA-Pro/activation.txt", "top.txt", "a b/c/d.txt"} {
		fi, err := os.Lstat(filepath.Join(home, rel))
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o644 || fi.Size() != 0 {
			t.Fatalf("%s: %v %v", rel, fi, err)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(home, "kept.txt")); string(data) != "x" {
		t.Fatalf("existing file changed: %q", data)
	}
}

// Conflicts name the container HOME path and the remedy, never remove
// anything (not even an empty directory, which may be a live mount point
// of the running container), and do not stop the other targets.
func TestHomeMountPointScriptConflicts(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "full", "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "plain"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "x"), filepath.Join(home, "link.txt")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", homeMountPointScript, "sh", home, "/home/u",
		"f:full", "f:empty", "d:plain", "d:plain/inner", "f:plain/x.txt", "f:link.txt", "f:ok.txt")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("script succeeded despite conflicts:\n%s", out)
	}
	for _, want := range []string{
		"HOME path /home/u/full is a directory, expected a regular file for the granted file; remove or rename it",
		"HOME path /home/u/empty is a directory, expected a regular file for the granted file;",
		"HOME path /home/u/plain is not a directory, expected a directory;",
		"HOME path /home/u/link.txt is a symlink, expected a regular file for the granted file;",
	} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
	if n := strings.Count(string(out), "HOME path /home/u/plain "); n != 1 {
		t.Fatalf("plain reported %d times:\n%s", n, out)
	}
	if _, err := os.Stat(filepath.Join(home, "full", "keep")); err != nil {
		t.Fatalf("non-empty directory content touched: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(home, "empty")); err != nil || !fi.IsDir() {
		t.Fatalf("empty directory removed: %v %v", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "x")); !os.IsNotExist(err) {
		t.Fatalf("script followed a symlink: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(home, "ok.txt")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("later target not prepared: %v %v", fi, err)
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
	suffix := " sh " + path.Join(homes.GuestRoot, homes.HomeRel(id)) + " " + home + " d:src/ws d:abx-px1/sub\n"
	end := strings.Index(calls, suffix)
	create := strings.Index(calls, "\ncreate ")
	if at < 0 || end < at || create < end {
		t.Fatalf("mount points must be prepared as the container user before create:\n%s", calls)
	}
}

// A HOME mount point conflict fails grant apply before the container
// changes are saved and without leaving an operation to resume.
func TestApplyGrantChecksHomeMountPointsBeforeCommit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	home, err := workspace.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	fakeReaper(t)
	root := filepath.Join(home, "src", "ws")
	file := filepath.Join(home, "LCEDA-Pro", "activation.txt")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	writeGrantFile(t, root, mountGrant(file))
	stub, err := os.ReadFile(dockerBin)
	if err != nil {
		t.Fatal(err)
	}
	conflict := "HOME path " + file + " is a directory, expected a regular file for the granted file"
	failing := strings.Replace(string(stub), `case " $* " in *" --home-stat "*)`,
		`case " $* " in *" f:LCEDA-Pro/activation.txt "*) echo "`+conflict+`" >&2; exit 1 ;; *" --home-stat "*)`, 1)
	if failing == string(stub) {
		t.Fatal("stub not patched")
	}
	if err := os.WriteFile(dockerBin, []byte(failing), 0o755); err != nil {
		t.Fatal(err)
	}
	clearCalls(t)
	_, err = ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), conflict) {
		t.Fatalf("err = %v", err)
	}
	if calls := readCalls(t); strings.Contains(calls, "\ncommit ") || strings.HasPrefix(calls, "commit ") {
		t.Fatalf("container changes saved before the mount point check:\n%s", calls)
	}
	if st, err := envstate.Load(id); err != nil || (st != nil && st.Operation != nil) {
		t.Fatalf("operation recorded: %+v %v", st, err)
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
