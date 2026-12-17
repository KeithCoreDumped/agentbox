//go:build agentbox_e2e_volume && (darwin || linux)

// Docker end-to-end tests for container replacement. They need a local Docker daemon and a
// local base image, never pull, and only touch resources they create:
// containers and images named abx-replace-test-*, the isolated HOME volume
// agentbox-e2e-homes-v1 (the agentbox_e2e_volume build tag), and XDG
// directories under a temporary directory in /tmp.
//
//	ABX_E2E=1 go test -tags agentbox_e2e_volume -run TestE2E -v ./internal/container/
//
// ABX_E2E_IMAGE must name a locally available base image. For the state
// migration test, ABX_E2E_OLD_CLI names a binary that uses the legacy
// container layout and the same isolated volume name. ABX_E2E_OLD_IMAGE
// names a locally available image compatible with that binary.
package container

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

type e2eEnv struct {
	t          *testing.T
	image      string
	prefix     string
	tmp        string
	containers []string
	images     []string
}

func e2eSetup(t *testing.T) *e2eEnv {
	t.Helper()
	if os.Getenv("ABX_E2E") != "1" {
		t.Skip("set ABX_E2E=1 to run Docker end-to-end tests")
	}
	if homes.VolumeName == "agentbox-homes-v1" {
		t.Fatal("e2e tests must be built with -tags agentbox_e2e_volume")
	}
	image := os.Getenv("ABX_E2E_IMAGE")
	if image == "" {
		t.Fatal("set ABX_E2E_IMAGE to the current, locally available base image")
	}
	dockerBin = "docker"
	if ok, err := ImagePresent(image); err != nil || !ok {
		t.Fatalf("base image %s not present locally (%v); e2e tests never pull", image, err)
	}
	var b [3]byte
	_, _ = rand.Read(b[:])
	e := &e2eEnv{t: t, image: image, prefix: "abx-replace-test-" + hex.EncodeToString(b[:])}
	tmp, err := os.MkdirTemp("/tmp", "abx-replace-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	e.tmp, _ = filepath.EvalSymlinks(tmp)
	t.Cleanup(e.cleanup)
	return e
}

func (e *e2eEnv) cleanup() {
	for _, c := range e.containers {
		_, _ = runDocker("rm", "-f", c)
	}
	for i := len(e.images) - 1; i >= 0; i-- {
		_, _ = runDocker("image", "rm", e.images[i])
	}
	if os.Getenv("ABX_E2E_KEEP") == "" {
		_ = os.RemoveAll(e.tmp)
	}
}

func (e *e2eEnv) docker(args ...string) string {
	e.t.Helper()
	out, err := runDocker(args...)
	if err != nil {
		e.t.Fatalf("docker %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out))
}

// run starts a plain test container (root, sleep) from image.
func (e *e2eEnv) run(name, image string) string {
	e.t.Helper()
	id := e.docker("run", "-d", "--name", e.prefix+"-"+name, "--user", "0", "--entrypoint", "sleep", image, "infinity")
	e.containers = append(e.containers, id)
	return id
}

func (e *e2eEnv) py(c, script string) string {
	e.t.Helper()
	out, err := runDocker("exec", "-u", "0", c, "python3", "-c", script)
	if err != nil {
		e.t.Fatalf("script in %s: %v\n%s", c, err, script)
	}
	return string(out)
}

func (e *e2eEnv) commit(c string) string {
	e.t.Helper()
	id, err := Commit(c, "", nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.images = append(e.images, id)
	return id
}

// manifestScript prints one line per filesystem entry: path, type, mode,
// owner, xattrs, content hash, link target, device numbers and hard-link
// group. A readdir-visible entry lstat cannot find (a whiteout residue) is
// printed as ENOENT. Arguments are excluded path prefixes.
const manifestScript = `
import hashlib, os, stat, sys
excl = [os.fsencode(a) for a in sys.argv[1:]]
groups = {}
out = []
def skip(p):
    return any(p == x or p.startswith(x + b'/') for x in excl)
def walk(p):
    if skip(p):
        return
    try:
        st = os.lstat(p)
    except FileNotFoundError:
        out.append([repr(p), 'ENOENT'])
        return
    m = st.st_mode
    rec = [repr(p), oct(stat.S_IFMT(m)), oct(stat.S_IMODE(m)), str(st.st_uid), str(st.st_gid)]
    try:
        xs = sorted(os.listxattr(p, follow_symlinks=False))
        rec.append(';'.join(x + '=' + os.getxattr(p, x, follow_symlinks=False).hex() for x in xs))
    except OSError as e:
        rec.append('xattr-error:' + str(e.errno))
    if stat.S_ISREG(m):
        h = hashlib.sha256()
        with open(p, 'rb') as f:
            for chunk in iter(lambda: f.read(1 << 20), b''):
                h.update(chunk)
        rec.append(str(st.st_size) + ':' + h.hexdigest())
        if st.st_nlink > 1:
            groups.setdefault((st.st_dev, st.st_ino), []).append(p)
            rec.append(('LINK', (st.st_dev, st.st_ino)))
    elif stat.S_ISLNK(m):
        rec.append('-> ' + repr(os.readlink(p)))
    elif stat.S_ISCHR(m) or stat.S_ISBLK(m):
        rec.append('dev=%d,%d' % (os.major(st.st_rdev), os.minor(st.st_rdev)))
    out.append(rec)
    if stat.S_ISDIR(m):
        for name in sorted(os.listdir(p)):
            walk(p.rstrip(b'/') + b'/' + name)
walk(b'/')
# Hard-link groups only count when two visible paths share an inode: a
# layered image can leave a lower-layer link count without a visible peer.
lines = []
for rec in out:
    parts = []
    for x in rec:
        if isinstance(x, tuple):
            members = groups[x[1]]
            if len(members) > 1:
                parts.append('link-group=' + repr(members[0]))
        else:
            parts.append(x)
    lines.append(' '.join(parts))
sys.stdout.write('\n'.join(lines) + '\n')
`

var baseExcludes = []string{"/proc", "/sys", "/dev", "/run/agentbox", "/etc/hostname", "/etc/hosts", "/etc/resolv.conf", "/.dockerenv", "/tmp"}

func (e *e2eEnv) manifest(c string, extra ...string) string {
	e.t.Helper()
	args := append([]string{"exec", "-u", "0", c, "python3", "-c", manifestScript}, append(append([]string{}, baseExcludes...), extra...)...)
	out, err := runDocker(args...)
	if err != nil {
		e.t.Fatalf("manifest of %s: %v", c, err)
	}
	return string(out)
}

// userXattr matches user.* extended attributes in a manifest line. docker
// commit itself only keeps security.capability (Docker's layer tar writer),
// so live-container manifests are compared without them; manifests of
// containers created from images are compared exactly.
var userXattr = regexp.MustCompile(`user\.[^=; ]+=[0-9a-f]*;?`)

func withoutUserXattrs(m string) string { return userXattr.ReplaceAllString(m, "") }

func manifestDiff(a, b string) string {
	la, lb := strings.Split(a, "\n"), strings.Split(b, "\n")
	ma := map[string]bool{}
	for _, l := range la {
		ma[l] = true
	}
	mb := map[string]bool{}
	for _, l := range lb {
		mb[l] = true
	}
	var d []string
	for _, l := range la {
		if !mb[l] {
			d = append(d, "- "+l)
		}
	}
	for _, l := range lb {
		if !ma[l] {
			d = append(d, "+ "+l)
		}
	}
	if len(d) > 40 {
		d = append(d[:40], fmt.Sprintf("... %d more", len(d)-40))
	}
	return strings.Join(d, "\n")
}

func (e *e2eEnv) requireBasePlusOne(image string, base []string) {
	e.t.Helper()
	e.requireBasePlus(image, base, 1)
}

// requireBasePlus asserts image is base plus n layers.
func (e *e2eEnv) requireBasePlus(image string, base []string, n int) {
	e.t.Helper()
	layers, err := imageRootFS(image)
	if err != nil {
		e.t.Fatal(err)
	}
	if len(layers) != len(base)+n {
		e.t.Fatalf("image %s has %d layers, want base %d + %d", image, len(layers), len(base), n)
	}
	for i := range base {
		if layers[i] != base[i] {
			e.t.Fatalf("layer %d of %s differs from the base", i, image)
		}
	}
}

// Three rounds of workspace changes plus sparse files, device nodes, long paths, non-UTF-8 names and a
// base whose own top layer has whiteouts and an opaque directory.
const roundBase = `
import os, shutil
os.remove('/etc/issue')
shutil.rmtree('/usr/share/doc/bzip2')
shutil.rmtree('/usr/share/doc/adduser'); os.mkdir('/usr/share/doc/adduser'); open('/usr/share/doc/adduser/base-only', 'w').write('b')
os.makedirs('/etc/abx-base-dir/sub'); open('/etc/abx-base-dir/file', 'w').write('base')
`

const round1 = `
import os, shutil, struct
os.makedirs('/opt/abx/sub', exist_ok=True)
open('/opt/abx/new.txt', 'w').write('new\n')
open('/opt/abx/sub/inner', 'w').write('inner\n')
with open('/opt/abx/big.bin', 'wb') as f: f.write(os.urandom(20 << 20))
open('/etc/debian_version', 'a').write('abx\n')
os.remove('/etc/motd')
shutil.rmtree('/usr/share/doc/bash')
shutil.rmtree('/usr/share/doc/apt'); os.mkdir('/usr/share/doc/apt'); open('/usr/share/doc/apt/only', 'w').write('x')
shutil.rmtree('/usr/share/doc/binutils'); open('/usr/share/doc/binutils', 'w').write('now a file')
os.link('/opt/abx/new.txt', '/opt/abx/new.link')
# Keep both names of each hard-link fixture in the same layer. Rootless
# overlay2 can report different inode identities for a lower file and an
# upper link to it, even when docker commit preserves the hard link.
shutil.copy2('/usr/bin/tar', '/opt/abx/capbin')
os.link('/opt/abx/capbin', '/opt/abx/capbin.link')
os.setxattr('/opt/abx/capbin', 'security.capability', struct.pack('<IIIII', 0x02000001, 1 << 13, 0, 0, 0))
os.chmod('/opt/abx/capbin', 0o4755)
os.symlink('/opt/abx/new.txt', '/opt/abx/sym')
os.symlink('/nonexistent', '/opt/abx/dangling')
os.chown('/opt/abx/new.txt', 1234, 5678)
os.chmod('/etc/host.conf', 0o600)
os.mkdir('/opt/abx/emptydir')
os.mkfifo('/opt/abx/fifo')
os.setxattr('/opt/abx/new.txt', 'user.abx', b'v1')
with open('/opt/abx/sparse', 'wb') as f:
    f.truncate(64 << 20); f.seek(32 << 20); f.write(b'middle')
p = '/opt/abx/long'
for i in range(12):
    p += '/' + 'd' * 30
os.makedirs(p); open(p + '/' + 'f' * 200, 'w').write('long')
os.mkdir(b'/opt/abx/\xff\xfe-dir'); open(b'/opt/abx/\xff\xfe-dir/\xc3\x28name', 'w').write('bad')
os.remove('/etc/abx-base-dir/file')
shutil.rmtree('/usr/share/doc/adduser')
`

// mknodDenied asserts that root in a workspace container cannot create
// character or block device nodes.
const mknodDenied = `
import errno, os, stat
for path, kind, dev in (('/tmp/abx-chardev', stat.S_IFCHR, os.makedev(1, 3)),
                        ('/tmp/abx-blkdev', stat.S_IFBLK, os.makedev(7, 0))):
    try:
        os.mknod(path, 0o600 | kind, dev)
    except OSError as e:
        if e.errno != errno.EPERM:
            raise
    else:
        raise SystemExit('mknod %s succeeded in a workspace container' % path)
os.mkfifo('/tmp/abx-fifo-probe'); os.remove('/tmp/abx-fifo-probe')
`

// round1Script is for plain test containers, which keep MKNOD. Rootless
// Docker cannot create device nodes in the container's user namespace.
func (e *e2eEnv) round1Script() string {
	e.t.Helper()
	rootless, err := dockerRootless()
	if err != nil {
		e.t.Fatal(err)
	}
	if rootless {
		return round1
	}
	return round1 + `
import stat
os.mknod('/opt/abx/chardev', 0o600 | stat.S_IFCHR, os.makedev(1, 3))
os.mknod('/opt/abx/blkdev', 0o600 | stat.S_IFBLK, os.makedev(7, 0))
`
}

const round2 = `
import os, shutil
os.remove('/opt/abx/big.bin')
shutil.rmtree('/opt/abx/sub')
with open('/opt/abx/new.link', 'w') as f: f.write('rewritten one end\n')
open('/etc/motd', 'w').write('recreated\n')
shutil.rmtree('/usr/share/doc/apt'); os.mkdir('/usr/share/doc/apt'); open('/usr/share/doc/apt/second', 'w').write('y')
shutil.rmtree('/usr/share/doc/base-files'); os.mkdir('/usr/share/doc/base-files'); open('/usr/share/doc/base-files/new', 'w').write('z')
os.rmdir('/opt/abx/emptydir'); open('/opt/abx/emptydir', 'w').write('file now')
os.remove('/opt/abx/fifo'); os.mkdir('/opt/abx/fifo')
open('/etc/bash.bashrc', 'a').write('# abx\n')
os.mkdir('/usr/share/doc/bash'); open('/usr/share/doc/bash/again', 'w').write('again')
os.remove('/usr/share/doc/binutils'); os.mkdir('/usr/share/doc/binutils'); open('/usr/share/doc/binutils/dir-again', 'w').write('d')
os.mkdir('/usr/share/doc/adduser'); open('/usr/share/doc/adduser/back', 'w').write('back')
`

const round3 = `
import os, shutil, struct
os.remove('/etc/issue.net')
shutil.rmtree('/opt/abx/long'); os.mkdir('/opt/abx/long'); open('/opt/abx/long/short', 'w').write('s')
os.mkdir('/usr/share/doc/bzip2'); open('/usr/share/doc/bzip2/back', 'w').write('b')
os.setxattr('/usr/bin/sed', 'security.capability', struct.pack('<IIIII', 0x02000001, 1 << 12, 0, 0, 0))
os.chown('/usr/bin/tar', 0, 1000)
shutil.rmtree('/etc/abx-base-dir')
`

func TestE2EFlattenRounds(t *testing.T) {
	e := e2eSetup(t)
	c0 := e.run("base", e.image)
	e.py(c0, roundBase)
	baseImg := e.commit(c0)
	base, err := imageRootFS(baseImg)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("custom base %s: %d layers (its top layer has whiteouts and an opaque directory)", shortImageID(baseImg), len(base))
	includeBase := containerdStore()
	cur := e.run("r0", baseImg)
	for i, script := range []string{e.round1Script(), round2, round3} {
		e.py(cur, script)
		before := e.manifest(cur)
		commit := e.commit(cur)
		tag := fmt.Sprintf("%s:r%d", e.prefix, i+1)
		e.images = append(e.images, tag)
		started := time.Now()
		res, err := flattenRoundTrip(commit, base, tag, map[string]string{"io.agentbox.test": e.prefix}, includeBase)
		if err != nil {
			t.Fatalf("round %d flatten: %v", i+1, err)
		}
		t.Logf("round %d: merged %d layers into 1 (%d entries, %d whiteouts, %d opaque) in %s", i+1, res.MergedLayers, res.Entries, res.Whiteouts, res.Opaques, time.Since(started).Round(time.Millisecond))
		// The daemon can report the OCI manifest digest as the image ID.
		e.requireBasePlusOne(tag, base)
		next := e.run(fmt.Sprintf("r%d", i+1), tag)
		after := e.manifest(next)
		committed := e.manifest(e.run(fmt.Sprintf("c%d", i+1), commit))
		if d := manifestDiff(committed, after); d != "" {
			t.Fatalf("round %d: flattened image differs from the committed image:\n%s", i+1, d)
		}
		if d := manifestDiff(withoutUserXattrs(before), withoutUserXattrs(after)); d != "" {
			t.Fatalf("round %d: filesystem differs from the original container:\n%s", i+1, d)
		}
		if lost := strings.Count(before, "user.abx") - strings.Count(after, "user.abx"); lost > 0 {
			t.Logf("round %d: docker commit dropped %d user.* xattrs (Docker behavior, unchanged by flattening)", i+1, lost)
		}
		if !strings.Contains(after, "security.capability=") {
			t.Fatalf("round %d: security.capability lost", i+1)
		}
		if strings.Contains(after, " ENOENT") {
			t.Fatalf("round %d: whiteout residue", i+1)
		}
		if i == 2 {
			// Compare diff IDs across repeated flattening. On the classic
			// store this also verifies loading an archive with base layers.
			fullTag := tag + "-full"
			e.images = append(e.images, fullTag)
			again, err := flattenRoundTrip(commit, base, fullTag, nil, true)
			if err != nil {
				t.Fatalf("flatten with base layers: %v", err)
			}
			if again.DiffID != res.DiffID {
				t.Fatalf("same input, different diff IDs: %s vs %s", res.DiffID, again.DiffID)
			}
			t.Logf("deterministic diff ID %s; archive with base layers also loads", res.DiffID)
		}
		cur = next
	}
}

func TestE2EFlattenScale(t *testing.T) {
	e := e2eSetup(t)
	c := e.run("scale", e.image)
	e.py(c, `
import os
for i in range(100):
    d = '/opt/scale/%03d' % i
    os.makedirs(d)
    for j in range(1000):
        open('%s/%04d' % (d, j), 'w').write('x%d\n' % j)
`)
	base, err := imageRootFS(e.image)
	if err != nil {
		t.Fatal(err)
	}
	commit := e.commit(c)
	runtime.GC()
	var m0 runtime.MemStats
	runtime.ReadMemStats(&m0)
	peak := m0.HeapInuse
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				if m.HeapInuse > peak {
					peak = m.HeapInuse
				}
			}
		}
	}()
	tag := e.prefix + ":scale"
	e.images = append(e.images, tag)
	started := time.Now()
	res, err := flattenRoundTrip(commit, base, tag, nil, containerdStore())
	close(done)
	if err != nil {
		t.Fatal(err)
	}
	var m1 runtime.MemStats
	runtime.ReadMemStats(&m1)
	t.Logf("100k files: save+merge+load %s, %d entries, TotalAlloc %d MiB, peak HeapInuse ~%d MiB (baseline %d MiB)",
		time.Since(started).Round(time.Millisecond), res.Entries, (m1.TotalAlloc-m0.TotalAlloc)>>20, peak>>20, m0.HeapInuse>>20)
	e.requireBasePlusOne(tag, base)
	c2 := e.run("scale2", tag)
	if a, b := e.manifest(c, "/usr", "/etc", "/var", "/root", "/home", "/bin", "/lib", "/sbin"), e.manifest(c2, "/usr", "/etc", "/var", "/root", "/home", "/bin", "/lib", "/sbin"); a != b {
		t.Fatalf("100k-file tree differs:\n%s", manifestDiff(a, b))
	}
}

// e2eAgentbox points every Agentbox path into the temporary directory and
// disables tool downloads.
func (e *e2eEnv) agentbox() (root string) {
	e.t.Helper()
	for _, k := range []string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		dir := filepath.Join(e.tmp, strings.ToLower(k))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			e.t.Fatal(err)
		}
		e.t.Setenv(k, dir)
	}
	oldRefresh, oldPrepare := refreshRunTools, prepareStartTools
	refreshRunTools = func(Info, bool, ...*hostinput.Reader) (map[string]tools.Entry, pkgcfg.Report, error) {
		return nil, pkgcfg.Report{}, nil
	}
	prepareStartTools = func(*Info, string) error { return nil }
	e.t.Cleanup(func() { refreshRunTools, prepareStartTools = oldRefresh, oldPrepare })
	root = filepath.Join(e.tmp, "ws")
	if err := os.MkdirAll(root, 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() {
		// Force-remove everything labelled for this test workspace, even
		// when a failed test left a journal that RemoveWorkspace refuses.
		id := workspace.ID(root, "default")
		_ = RemoveWorkspace(workspace.ID(root, "default"), io.Discard, nil)
		if infos, err := ListWorkspace(id); err == nil {
			for _, c := range infos {
				_, _ = runDocker("rm", "-f", c.ID)
			}
		}
		for i := 0; i < 3; i++ {
			out, _ := runDocker("image", "ls", "--all", "-q", "--no-trunc", "--filter", "label="+LabelWorkspaceID+"="+id)
			for _, img := range strings.Fields(string(out)) {
				_, _ = runDocker("image", "rm", "-f", img)
			}
		}
		_, _ = runDocker("volume", "rm", homes.VolumeName)
	})
	return root
}

func (e *e2eEnv) grant(root string, mounts ...string) {
	e.t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "workspace = %q\n", root)
	for _, m := range mounts {
		fmt.Fprintf(&b, "[[mount]]\npath = %q\nmode = \"ro\"\n", m)
	}
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *e2eEnv) mountDir(name string) string {
	e.t.Helper()
	dir := filepath.Join(e.tmp, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		e.t.Fatal(err)
	}
	return dir
}

// only asserts the workspace has exactly one container, named
// <project>-<id12>, and returns it.
func (e *e2eEnv) only(root string) Info {
	e.t.Helper()
	id := workspace.ID(root, "default")
	infos, err := ListWorkspace(id)
	if err != nil {
		e.t.Fatal(err)
	}
	if len(infos) != 1 || infos[0].Name != workspace.ContainerName(root, "default") || infos[0].LegacyLayout() {
		var names []string
		for _, c := range infos {
			names = append(names, c.Name)
		}
		e.t.Fatalf("want one container %s, have %v", workspace.ContainerName(root, "default"), names)
	}
	st, _ := envstate.Load(id)
	if st == nil || len(st.Generations) != 1 || st.Operation != nil || !infos[0].SameID(st.ContainerID) {
		e.t.Fatalf("state %+v", st)
	}
	return infos[0]
}

func (e *e2eEnv) agentboxManifest(c Info, mounts ...string) string {
	_, home, _ := createHostUser(c.Workspace())
	return e.manifest(c.ID, append([]string{home, c.Workspace(), tools.GuestRoot}, mounts...)...)
}

func TestE2EAgentboxLifecycle(t *testing.T) {
	e := e2eSetup(t)
	root := e.agentbox()
	id := workspace.ID(root, "default")
	var log strings.Builder
	c, created, err := Ensure(root, "default", e.image, &log)
	if err != nil || !created {
		t.Fatalf("create: %v\n%s", err, log.String())
	}
	if c.Name != workspace.ContainerName(root, "default") || c.RunDir() != paths.WorkspaceRunDir(id[:12], 1) {
		t.Fatalf("name %s run dir %s", c.Name, c.RunDir())
	}
	base, err := imageRootFS(e.image)
	if err != nil {
		t.Fatal(err)
	}
	e.py(c.ID, roundBase)
	// Workspace containers drop MKNOD: device nodes fail with EPERM, FIFOs
	// still work. round1 (without device nodes) carries the FIFO fixture.
	e.py(c.ID, mknodDenied)
	e.py(c.ID, round1)
	if _, err := runDocker("exec", c.ID, "sh", "-c", `echo home > "$HOME/abx-home-file"`); err != nil {
		t.Fatal(err)
	}

	// Four grant applies: each commit is used directly and adds one layer
	// (up to maxSnapshotLayers), contents kept.
	var mounts []string
	for i := 1; i <= 4; i++ {
		before := e.agentboxManifest(*c, mounts...)
		prev := *c
		mounts = append(mounts, e.mountDir(fmt.Sprintf("mount%d", i)))
		e.grant(root, mounts...)
		plan, err := PlanApplyGrant(root, "default", e.image)
		if err != nil || len(plan.Actions) == 0 || plan.Actions[0] != "1 mount added" {
			t.Fatalf("plan %d: %+v %v", i, plan, err)
		}
		var out strings.Builder
		started := time.Now()
		res, err := ApplyGrant(root, "default", e.image, Options{Yes: true}, &out)
		if err != nil {
			t.Fatalf("grant apply %d: %v\n%s", i, err, out.String())
		}
		t.Logf("grant apply %d (%s):\n%s", i, time.Since(started).Round(time.Millisecond), out.String())
		got := e.only(root)
		c = &got
		if c.ID == prev.ID || !res.Replaced {
			t.Fatal("container was not replaced")
		}
		if old, _ := inspectByNameOrID(prev.ID); old != nil {
			t.Fatal("old container kept")
		}
		if _, err := os.Stat(prev.RunDir()); !os.IsNotExist(err) {
			t.Fatalf("old run dir kept: %v", err)
		}
		e.requireBasePlus(c.Image, base, i)
		if tagID := ImageDigest(SnapshotTag(id)); tagID != c.Image {
			t.Fatalf("snapshot tag %s points at %s, container uses %s", SnapshotTag(id), tagID, c.Image)
		}
		// The classic store keeps the earlier snapshots as parents; the
		// containerd store shares their layers by content.
		wantSnaps := i
		if containerdStore() {
			wantSnaps = 1
		}
		if snaps, _, _ := workspaceSnapshots(id); len(snaps) != wantSnaps {
			t.Fatalf("saved-change images: %v, want %d", snaps, wantSnaps)
		}
		after := e.agentboxManifest(*c, mounts...)
		if d := manifestDiff(withoutUserXattrs(before), withoutUserXattrs(after)); d != "" {
			t.Fatalf("grant apply %d changed the filesystem:\n%s", i, d)
		}
		e.py(c.ID, fmt.Sprintf("open('/opt/abx-round-%d', 'w').write('r')", i))
	}

	// Failure after commit, in the flatten of the fifth layer: the old
	// container keeps running; rerunning adopts the committed image and
	// flattens it to base + 1 layer.
	mounts = append(mounts, e.mountDir("mount5"))
	e.grant(root, mounts...)
	realFlatten := flattenImage
	flattenImage = func(string, []string, string, map[string]string, snapshotTransfer) (string, error) {
		return "", fmt.Errorf("injected failure after commit")
	}
	_, err = ApplyGrant(root, "default", e.image, Options{Yes: true}, io.Discard)
	flattenImage = realFlatten
	if err == nil {
		t.Fatal("injected failure ignored")
	}
	if cur, _ := inspectByNameOrID(c.ID); cur == nil || !cur.Running() {
		t.Fatal("old container not kept running")
	}
	st, _ := envstate.Load(id)
	if st.Operation == nil || st.Operation.Command != "grant apply" || st.Operation.CommitImageID == "" {
		t.Fatalf("journal %+v", st.Operation)
	}
	commitImage := st.Operation.CommitImageID
	if _, err := ApplyGrant(root, "default", e.image, Options{Yes: true}, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := e.only(root)
	c = &got
	if ok, _ := ImagePresent(commitImage); ok {
		t.Fatal("intermediate commit image kept")
	}
	e.requireBasePlusOne(c.Image, base)
	if snaps, _, _ := workspaceSnapshots(id); len(snaps) != 1 {
		t.Fatalf("snapshot chain left after flattening: %v", snaps)
	}

	// A CLI killed during the commit phase: the old container stays, the
	// rerun completes.
	mounts = append(mounts, e.mountDir("mount6"))
	e.grant(root, mounts...)
	e.py(c.ID, "open('/opt/abx-big', 'wb').write(__import__('os').urandom(300 << 20))")
	before := e.agentboxManifest(*c, mounts[:len(mounts)-1]...)
	killed := e.killDuringCommit(root)
	t.Logf("killed the CLI during the commit phase (%s)", killed)
	// docker commit pauses the container; the daemon finishes (and
	// unpauses) on its own after the client is killed.
	var states []string
	for i := 0; i < 300; i++ {
		cur, _ := inspectByNameOrID(c.ID)
		if cur == nil {
			t.Fatal("old container removed by the kill")
		}
		if len(states) == 0 || states[len(states)-1] != cur.State {
			states = append(states, cur.State)
		}
		if cur.Running() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("old container states after the kill: %v", states)
	if a := Evaluate(root, "default", e.image); !a.Blocked || !strings.Contains(a.Messages(), "agentbox grant apply") {
		t.Fatalf("status after kill: %+v", a.Findings)
	}
	if _, err := ApplyGrant(root, "default", e.image, Options{Yes: true}, io.Discard); err != nil {
		t.Fatal(err)
	}
	got = e.only(root)
	c = &got
	e.requireBasePlus(c.Image, base, 2)
	if d := manifestDiff(withoutUserXattrs(before), withoutUserXattrs(e.agentboxManifest(*c, mounts...))); d != "" {
		t.Fatalf("resumed grant apply changed the filesystem:\n%s", d)
	}

	// Same-epoch upgrade keeps the container and copies missing image files.
	e.py(c.ID, "import os; os.remove('/etc/profile.d/agentbox.sh')")
	man, err := localReleaseManifest(e.image)
	if err != nil {
		t.Skipf("no local environment manifest for %s: %v", e.image, err)
	}
	if err := cacheRelease(e.image, man); err != nil {
		t.Fatal(err)
	}
	a := Evaluate(root, "default", e.image)
	if a.Upgrade {
		t.Fatalf("assessment %+v", a.Findings)
	}
	warn, _ := ImageFileWarnings(*c)
	if len(warn) != 1 || !strings.Contains(warn[0], "agentbox upgrade") {
		t.Fatalf("image file warning %v", warn)
	}
	var out strings.Builder
	up, err := Upgrade(root, "default", e.image, Options{}, &out)
	if err != nil {
		t.Fatalf("upgrade: %v\n%s", err, out.String())
	}
	if up.ID != c.ID {
		t.Fatal("same-epoch upgrade replaced the container")
	}
	if warn, _ := ImageFileWarnings(*up); len(warn) != 0 || !strings.Contains(out.String(), "added /etc/profile.d/agentbox.sh") {
		t.Fatalf("image file not delivered: %v\n%s", warn, out.String())
	}

	// Reset discards the writable layer and keeps HOME.
	if _, err := Reset(root, "default", e.image, Options{}, io.Discard); err == nil {
		t.Fatal("reset without confirmation")
	}
	r, err := Reset(root, "default", e.image, Options{Yes: true}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	got = e.only(root)
	if got.ID != r.ID || r.SnapshotImage() != "" {
		t.Fatalf("reset %+v", r)
	}
	if out, _ := runDocker("exec", r.ID, "sh", "-c", `test ! -e /opt/abx/new.txt && test ! -e /opt/abx-round-1 && cat "$HOME/abx-home-file"`); strings.TrimSpace(string(out)) != "home" {
		t.Fatalf("reset kept the writable layer or lost HOME: %q", out)
	}
	if snaps, _, _ := workspaceSnapshots(id); len(snaps) != 0 {
		t.Fatalf("saved-change images left after reset: %v", snaps)
	}
	l, _ := imageRootFS(r.Image)
	if len(l) != len(base) {
		t.Fatalf("reset container image has %d layers", len(l))
	}
}

// killDuringCommit runs grant apply in a child process and SIGKILLs it
// once the journal reaches the commit phase.
func (e *e2eEnv) killDuringCommit(root string) string {
	e.t.Helper()
	return e.killWhen(root, e.image, "the commit phase", func(op *envstate.Operation) (bool, string) {
		if op.Phase != envstate.PhaseCommit || op.SnapshotToken == "" {
			return false, ""
		}
		if out, err := exec.Command("pgrep", "-f", "docker commit").Output(); err == nil && len(out) > 0 {
			return true, "docker commit was running"
		}
		return true, "before docker commit returned"
	})
}

// killWhen runs grant apply with image in a child process and SIGKILLs it
// once ready accepts the journal.
func (e *e2eEnv) killWhen(root, image, what string, ready func(*envstate.Operation) (bool, string)) string {
	e.t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run", "^TestE2EChildApplyGrant$")
	cmd.Env = append(os.Environ(), "ABX_E2E_CHILD_ROOT="+root, "ABX_E2E_IMAGE="+image)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	id := workspace.ID(root, "default")
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		st, _ := envstate.LoadReferences(id)
		if st != nil && st.Operation != nil {
			if ok, note := ready(st.Operation); ok {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				_ = cmd.Wait()
				return note
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Wait()
	e.t.Fatalf("child never reached %s", what)
	return ""
}

func TestE2EChildApplyGrant(t *testing.T) {
	root := os.Getenv("ABX_E2E_CHILD_ROOT")
	if root == "" {
		t.Skip("child helper")
	}
	dockerBin = "docker"
	refreshRunTools = func(Info, bool, ...*hostinput.Reader) (map[string]tools.Entry, pkgcfg.Report, error) {
		return nil, pkgcfg.Report{}, nil
	}
	prepareStartTools = func(*Info, string) error { return nil }
	_, _ = ApplyGrant(root, "default", os.Getenv("ABX_E2E_IMAGE"), Options{Yes: true}, io.Discard)
}

// localReleaseManifest reads the environment manifest from the local env
// image (never pulled).
func localReleaseManifest(image string) (*release.Manifest, error) {
	v := ImageVersion(image)
	if !v.Versioned() {
		return nil, fmt.Errorf("unversioned image")
	}
	name := strings.SplitN(image, "@", 2)[0]
	if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
		name = name[:i]
	}
	ref := strings.Replace(name, "agentbox-base", "agentbox-env", 1) + ":" + v.String()
	if ok, err := ImagePresent(ref); err != nil || !ok {
		return nil, fmt.Errorf("%s not present locally", ref)
	}
	data, err := readImageFile(ref, "/manifest.json")
	if err != nil {
		return nil, err
	}
	return release.Parse(data)
}

// State from a CLI using the legacy container layout: three generations
// with a snapshot chain, legacy names and run directories, and an unfinished
// rollback journal. One upgrade migrates it (docs/design/upgrade-and-migration.md §9).
func TestE2ELegacyStateMigration(t *testing.T) {
	old := os.Getenv("ABX_E2E_OLD_CLI")
	if old == "" {
		t.Skip("set ABX_E2E_OLD_CLI to an Agentbox binary with the legacy container layout built with the isolated volume name")
	}
	e := e2eSetup(t)
	oldImage := os.Getenv("ABX_E2E_OLD_IMAGE")
	if oldImage == "" {
		t.Fatal("set ABX_E2E_OLD_IMAGE to the base image compatible with ABX_E2E_OLD_CLI")
	}
	base, err := imageRootFS(oldImage)
	if err != nil {
		t.Fatal(err)
	}
	root := e.agentbox()
	id := workspace.ID(root, "default")
	cfg := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf("[image]\ntag = %q\n", oldImage)), 0o600); err != nil {
		t.Fatal(err)
	}
	oldManifest, err := localReleaseManifest(oldImage)
	if err != nil {
		t.Fatal(err)
	}
	if err := cacheRelease(oldImage, oldManifest); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(e.tmp, "bin")
	os.MkdirAll(bin, 0o755)
	dockerPath, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(dockerPath, filepath.Join(bin, "docker"))
	runOld := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(old, args...)
		var env []string
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "PATH=") {
				env = append(env, kv)
			}
		}
		cmd.Env = append(env, "PATH="+bin+":/usr/bin:/bin")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("old agentbox %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	runOld("manage", root)
	runOld("start", root)
	first, err := Find(id)
	if err != nil || first == nil || !first.LegacyLayout() {
		t.Fatalf("old CLI container %+v %v", first, err)
	}
	e.py(first.ID, roundBase)
	e.py(first.ID, e.round1Script())
	m1 := e.mountDir("legacy-m1")
	e.grant(root, m1)
	runOld("upgrade", root)
	second, _ := Find(id)
	e.py(second.ID, round2)
	m2 := e.mountDir("legacy-m2")
	e.grant(root, m1, m2)
	runOld("upgrade", root)
	third, _ := Find(id)
	infos, _ := ListWorkspace(id)
	snaps, _, _ := workspaceSnapshots(id)
	t.Logf("old CLI state: %d containers (active %s), %d snapshot images", len(infos), third.Name, len(snaps))
	if len(infos) != 3 || len(snaps) < 2 {
		t.Fatalf("fixture: %d containers, %d snapshots", len(infos), len(snaps))
	}
	// The revision migration installs the current helper. Verify it
	// separately from the rest of the preserved filesystem.
	helper := GuestExecBin
	before := e.agentboxManifest(*third, m1, m2, helper)
	// The cache holds one image binding. Switch it after the old CLI exits.
	man, err := localReleaseManifest(e.image)
	if err != nil {
		t.Fatal(err)
	}
	if err := cacheRelease(e.image, man); err != nil {
		t.Fatal(err)
	}
	// An unfinished rollback journal.
	st, _ := envstate.Load(id)
	st.Operation = &envstate.Operation{Kind: envstate.OpRollback, Status: envstate.StatusFailed, Phase: envstate.PhaseSwitching, SourceGeneration: st.ActiveGeneration, TargetGeneration: 1, OldRunning: true}
	raw, _ := json.MarshalIndent(st, "", "  ")
	raw = []byte(strings.Replace(string(raw), fmt.Sprintf(`"schemaVersion": %d`, envstate.SchemaVersion), `"schemaVersion": 3`, 1))
	if err := os.WriteFile(paths.EnvStateFile(id), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	a := Evaluate(root, "default", e.image)
	if !a.Blocked || !strings.Contains(a.Messages(), "agentbox upgrade") {
		t.Fatalf("status of legacy state: %+v", a.Findings)
	}
	plan, err := PlanUpgrade(root, "default", e.image)
	if err != nil {
		t.Fatal(err)
	}
	var prompt *Prompt
	for i := range plan.Prompts {
		if plan.Prompts[i].Kind == "old-containers" {
			prompt = &plan.Prompts[i]
		}
	}
	if prompt == nil || len(prompt.Items) != 2 || prompt.Question != "Remove 2 old containers?" {
		t.Fatalf("plan %+v", plan)
	}
	t.Logf("migration plan: %v\n%s%s [y/N]", plan.Actions, prompt.Text(), prompt.Question)
	declined := Options{Confirm: func(Prompt) (bool, error) { return false, nil }}
	if _, err := Upgrade(root, "default", e.image, declined, io.Discard); err == nil {
		t.Fatal("declined migration went ahead")
	}
	if infos, _ := ListWorkspace(id); len(infos) != 3 {
		t.Fatal("declining removed containers")
	}
	var out strings.Builder
	c, err := Upgrade(root, "default", e.image, Options{Yes: true}, &out)
	if err != nil {
		t.Fatalf("migration: %v\n%s", err, out.String())
	}
	t.Logf("migration output:\n%s", out.String())
	got := e.only(root)
	if got.ID != c.ID || got.RunDir() != paths.WorkspaceRunDir(id[:12], got.Generation()) {
		t.Fatalf("migrated container %+v", got)
	}
	// The move commits on top of the legacy snapshot chain and uses the
	// commit directly while it stays within maxSnapshotLayers.
	layers, err := imageRootFS(got.Image)
	if err != nil {
		t.Fatal(err)
	}
	n := len(layers) - len(base)
	if n < 1 || n > maxSnapshotLayers {
		t.Fatalf("migrated image has base + %d layers, want 1..%d", n, maxSnapshotLayers)
	}
	e.requireBasePlus(got.Image, base, n)
	if protocol := e.docker("exec", got.ID, helper, auxfiles.ProtocolFlag); protocol != strconv.Itoa(auxfiles.ProtocolVersion) {
		t.Fatalf("migrated helper protocol: got %s, want %d", protocol, auxfiles.ProtocolVersion)
	}
	// The classic store keeps the chain as parents of the commit; the
	// containerd store removes the earlier snapshots.
	wantSnaps := n
	if containerdStore() {
		wantSnaps = 1
	}
	if snaps, _, _ := workspaceSnapshots(id); len(snaps) != wantSnaps {
		t.Fatalf("saved-change images after migration: %v, want %d", snaps, wantSnaps)
	}
	for _, n := range []string{first.Name, second.Name, third.Name} {
		if _, err := os.Stat(paths.RunDir(n)); !os.IsNotExist(err) {
			t.Fatalf("legacy run dir %s kept", n)
		}
	}
	st, _ = envstate.Load(id)
	if st.SchemaVersion != envstate.SchemaVersion || st.Operation != nil {
		t.Fatalf("state %+v", st)
	}
	if st.Version() != ImageVersion(e.image) {
		t.Fatalf("migrated environment: got %s, want %s", st.Version(), ImageVersion(e.image))
	}
	if d := manifestDiff(withoutUserXattrs(before), withoutUserXattrs(e.agentboxManifest(got, m1, m2, helper))); d != "" {
		t.Fatalf("migration changed the filesystem:\n%s", d)
	}
	var names []string
	for _, n := range []string{first.Name, second.Name, third.Name} {
		if c, _ := inspectByNameOrID(n); c != nil {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if len(names) != 0 {
		t.Fatalf("legacy containers left: %v", names)
	}
}

func TestE2EReplacementTransfersTmp(t *testing.T) {
	e := e2eSetup(t)
	root := e.agentbox()
	id := workspace.ID(root, "default")
	c, created, err := Ensure(root, "default", e.image, io.Discard)
	if err != nil || !created {
		t.Fatalf("creating workspace: %v", err)
	}
	// A change outside /tmp so the replacement commits instead of
	// skipping the commit of an unchanged container.
	e.py(c.ID, `
import os, socket
open('/opt/abx-saved-change', 'w').write('x')
os.mkdir('/tmp/saved')
p = '/tmp/saved/file'
open(p, 'wb').write(b'payload')
os.chown(p, 1234, 2345)
os.chmod(p, 0o640)
os.utime(p, ns=(100_000_000_000, 120_123_456_789))
os.setxattr(p, 'user.binary', b'a\x00b')
os.link(p, '/tmp/saved/hard')
os.symlink('/opt', '/tmp/saved/sym')
os.mkfifo('/tmp/saved/fifo')
s = socket.socket(socket.AF_UNIX)
s.bind('/tmp/saved/socket')
`)
	checkData := func(c string) {
		t.Helper()
		e.py(c, `
import os, stat
p = '/tmp/saved/file'
s = os.stat(p)
assert open(p,'rb').read() == b'payload'
assert s.st_mode & 0o777 == 0o640 and s.st_uid == 1234 and s.st_gid == 2345
assert s.st_mtime_ns == 120_123_456_789
assert os.getxattr(p,'user.binary') == b'a\x00b'
assert os.stat('/tmp/saved/hard').st_ino == s.st_ino
assert os.readlink('/tmp/saved/sym') == '/opt'
assert stat.S_ISFIFO(os.stat('/tmp/saved/fifo').st_mode)
`)
	}
	mount := e.mountDir("change")
	e.grant(root, mount)
	if err := Stop(c.ID); err != nil {
		t.Fatal(err)
	}
	_, err = ApplyGrant(root, "default", e.image, Options{}, io.Discard)
	var needsConfirmation *ConfirmationRequiredError
	if !errors.As(err, &needsConfirmation) || needsConfirmation.Prompt.Estimate == nil {
		t.Fatalf("expected size confirmation, got %v", err)
	}
	_, err = ApplyGrant(root, "default", e.image, Options{Confirm: func(Prompt) (bool, error) {
		return false, nil
	}}, io.Discard)
	if !errors.Is(err, ErrDeclined) {
		t.Fatalf("decline returned %v", err)
	}
	if cur := e.only(root); cur.ID != c.ID || cur.Running() {
		t.Fatalf("decline changed container ID or running state: %s %s", cur.ID, cur.State)
	}
	if err := rawStart(c.ID); err != nil {
		t.Fatal(err)
	}
	realExec := tmpExec
	t.Cleanup(func() { tmpExec = realExec })
	tmpExec = func(ctx context.Context, target Info, helper, action string, in io.Reader, out io.Writer) (transferStats, error) {
		if action == "--tmp-import" && target.ID != c.ID {
			return transferStats{}, errors.New("injected failure importing /tmp")
		}
		return realExec(ctx, target, helper, action, in, out)
	}
	if _, err := ApplyGrant(root, "default", e.image, Options{Yes: true}, os.Stdout); err == nil {
		t.Fatal("expected an import failure")
	}
	if cur, err := Find(id); err != nil || cur == nil || cur.ID != c.ID {
		t.Fatalf("failed replacement switched to %+v (%v)", cur, err)
	}
	checkData(c.ID)
	st, err := envstate.Load(id)
	if err != nil || st.Operation == nil {
		t.Fatalf("loading replacement journal: %v", err)
	}
	dir, err := tmpOperationDir(st.Operation)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("temporary directory after rollback: %v", err)
	}

	tmpExec = realExec
	if os.Getenv("ABX_E2E_TMP_LARGE") == "1" {
		e.py(c.ID, `
with open('/tmp/saved/large', 'wb') as f:
    f.truncate(11 << 30)
with open('/opt/saved-large', 'wb') as f:
    f.truncate(1 << 30)
`)
		// Start a fresh snapshot for the large-file measurement.
		if snap, _ := envstate.Load(id); snap.Operation != nil {
			for _, img := range []string{snap.Operation.SnapshotImageID, snap.Operation.CommitImageID} {
				if img != "" {
					e.docker("rmi", "-f", img)
				}
			}
		}
	}
	start := time.Now()
	res, err := ApplyGrant(root, "default", e.image, Options{Yes: true}, os.Stdout)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("grant apply: %s", time.Since(start).Round(time.Millisecond))
	got := e.only(root)
	if got.ID == c.ID || !res.Replaced {
		t.Fatal("workspace container was not replaced")
	}
	checkData(got.ID)
	e.docker("exec", got.ID, "test", "!", "-S", "/tmp/saved/socket")
	base, err := imageRootFS(e.image)
	if err != nil {
		t.Fatal(err)
	}
	e.requireBasePlusOne(got.Image, base)
	probe := e.run("snapshot-probe", got.Image)
	e.docker("exec", probe, "test", "!", "-e", "/tmp/saved")
	if os.Getenv("ABX_E2E_TMP_LARGE") == "1" {
		e.docker("exec", got.ID, "sh", "-c", `test "$(stat -c %s /tmp/saved/large)" = 11811160064 && test "$(stat -c %s /opt/saved-large)" = 1073741824`)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("temporary directory after replacement: %v", err)
	}
}

// tmpListing prints /tmp entries with type, mode, owner, content hash and
// link target.
const tmpListing = `
import hashlib, os, stat
for d, dirs, files in os.walk('/tmp'):
    # Mount points (workspace and grant mounts under a /tmp root) are
    # created per container, not transferred.
    dirs[:] = sorted(x for x in dirs if not os.path.ismount(os.path.join(d, x)))
    for n in sorted(dirs + files):
        p = os.path.join(d, n)
        s = os.lstat(p)
        rec = [p, oct(s.st_mode), str(s.st_uid), str(s.st_gid)]
        if stat.S_ISREG(s.st_mode):
            rec.append(hashlib.sha256(open(p, 'rb').read()).hexdigest())
        elif stat.S_ISLNK(s.st_mode):
            rec.append('-> ' + os.readlink(p))
        print(' '.join(rec))
`

// Docker cannot start a stopped
// container whose bind source is gone, so grant apply dropping that source
// keeps /tmp in the commit; the new container has the same /tmp.
func TestE2EMissingBindSourceKeepsTmpInCommit(t *testing.T) {
	e := e2eSetup(t)
	root := e.agentbox()
	mount := e.mountDir("gone")
	e.grant(root, mount)
	c, created, err := Ensure(root, "default", e.image, io.Discard)
	if err != nil || !created {
		t.Fatalf("creating workspace: %v", err)
	}
	e.py(c.ID, `
import os
os.mkdir('/tmp/saved')
p = '/tmp/saved/file'
open(p, 'wb').write(b'payload')
os.chown(p, 1234, 2345)
os.chmod(p, 0o640)
os.symlink('/opt', '/tmp/saved/sym')
os.mkfifo('/tmp/saved/fifo')
`)
	before := e.py(c.ID, tmpListing)
	if !strings.Contains(before, "/tmp/saved/file") {
		t.Fatalf("fixture /tmp:\n%s", before)
	}
	if err := Stop(c.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(mount); err != nil {
		t.Fatal(err)
	}
	e.waitStartRefused(c.ID, mount)
	e.grant(root)
	var out strings.Builder
	res, err := ApplyGrant(root, "default", e.image, Options{Yes: true}, &out)
	if err != nil {
		t.Fatalf("grant apply: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "unknown  (container cannot start; saved with other changes)") || strings.Contains(out.String(), "exporting /tmp") {
		t.Fatalf("output:\n%s", out.String())
	}
	got := e.only(root)
	if got.ID == c.ID || !res.Replaced || got.Running() {
		t.Fatalf("new container %s replaced=%v state=%s", got.ID, res.Replaced, got.State)
	}
	for _, m := range got.HostMounts {
		if m.Source == mount {
			t.Fatalf("new container still mounts %s", mount)
		}
	}
	base, err := imageRootFS(e.image)
	if err != nil {
		t.Fatal(err)
	}
	e.requireBasePlusOne(got.Image, base)
	if err := rawStart(got.ID); err != nil {
		t.Fatal(err)
	}
	// On Linux the dropped mount point lies under /tmp. The old listing saw
	// the mounted source; the commit keeps the empty mount point directory
	// Docker created, owned by root, as it does for mount points elsewhere.
	after := e.py(got.ID, tmpListing)
	if strings.HasPrefix(mount, "/tmp/") {
		if out := e.py(got.ID, "import os, sys\nsys.stdout.write(str(os.listdir("+strconv.Quote(mount)+")))"); out != "[]" {
			t.Fatalf("dropped mount point %s in the new container: %s", mount, out)
		}
	}
	if b, a := withoutPath(before, mount), withoutPath(after, mount); a != b {
		t.Fatalf("/tmp differs:\n%s", manifestDiff(b, a))
	}
	probe := e.run("snapshot-probe", got.Image)
	e.docker("exec", probe, "test", "-f", "/tmp/saved/file")
	if _, err := os.Lstat(mount); !os.IsNotExist(err) {
		t.Fatalf("missing source was created: %v", err)
	}
}

// Dropping a missing bind source
// and adding a new mount in one grant apply succeeds; the content check
// cannot start the old container and lists the new mount as not checked.
func TestE2EMissingBindSourceAddsMount(t *testing.T) {
	e := e2eSetup(t)
	root := e.agentbox()
	gone := e.mountDir("gone")
	added := e.mountDir("added")
	e.grant(root, gone)
	c, created, err := Ensure(root, "default", e.image, io.Discard)
	if err != nil || !created {
		t.Fatalf("creating workspace: %v", err)
	}
	if err := Stop(c.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	e.waitStartRefused(c.ID, gone)
	e.grant(root, added)
	var prompts []Prompt
	res, err := ApplyGrant(root, "default", e.image, Options{Confirm: func(p Prompt) (bool, error) {
		prompts = append(prompts, p)
		return true, nil
	}}, io.Discard)
	if err != nil {
		t.Fatalf("grant apply: %v", err)
	}
	if len(prompts) != 2 || prompts[0].Kind != "shadow" ||
		!strings.Contains(prompts[0].Text(), "because it cannot be started") ||
		!strings.Contains(prompts[0].Text(), added+" (old - -> new "+added+"): not checked") {
		t.Fatalf("prompts %+v", prompts)
	}
	got := e.only(root)
	if !res.Replaced || got.ID == c.ID {
		t.Fatalf("new container %s replaced=%v", got.ID, res.Replaced)
	}
	hasAdded := false
	for _, m := range got.HostMounts {
		if m.Source == gone {
			t.Fatalf("new container still mounts %s", gone)
		}
		hasAdded = hasAdded || m.Source == added
	}
	if !hasAdded {
		t.Fatalf("new container does not mount %s: %+v", added, got.HostMounts)
	}
	if err := rawStart(got.ID); err != nil {
		t.Fatal(err)
	}
}

// waitStartRefused waits until Docker refuses to start the stopped
// container id because src is gone. OrbStack can still start it for a few
// seconds after the source is deleted; such a start is stopped again. Some
// daemons recreate a missing source, so it is removed after each attempt.
func (e *e2eEnv) waitStartRefused(id, src string) {
	e.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		_, err := runDocker("start", id)
		if rmErr := os.RemoveAll(src); rmErr != nil {
			e.t.Fatal(rmErr)
		}
		if err != nil {
			return
		}
		if err := Stop(id); err != nil {
			e.t.Fatal(err)
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("Docker still starts %s without %s", id, src)
		}
		time.Sleep(2 * time.Second)
	}
}

// withoutPath drops the tmpListing records of p and everything below it.
func withoutPath(listing, p string) string {
	var keep []string
	for _, line := range strings.Split(listing, "\n") {
		name, _, _ := strings.Cut(line, " ")
		if name == p || strings.HasPrefix(name, p+"/") {
			continue
		}
		keep = append(keep, line)
	}
	return strings.Join(keep, "\n")
}

func TestE2EWorkspaceSessionLists(t *testing.T) {
	e := e2eSetup(t)
	root := e.agentbox()
	other := e.mountDir("other-workspace")
	t.Cleanup(func() {
		id := workspace.ID(other, "default")
		if err := RemoveWorkspace(id, io.Discard, nil); err != nil {
			t.Errorf("remove other workspace: %v", err)
		}
	})
	home := e.mountDir("isolated-home")
	bin := e.mountDir("bin")
	dockerPath, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dockerPath, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(bin, "agentbox")
	build := exec.Command("go", "build", "-tags", "agentbox_e2e_volume", "-o", cli, "../../cmd/agentbox")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build Agentbox: %v\n%s", err, out)
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(cli, args...)
		cmd.Env = append(os.Environ(),
			"HOME="+home, "PATH="+bin, "AGENTBOX_MODE=", "AGENTBOX_MANAGED=",
			"GITHUB_TOKEN=config-e2e-global", "HF_TOKEN=config-e2e-prefix",
			"ABX_LOCAL_TOKEN=config-e2e-local", "ABX_DENIED=config-e2e-denied",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("agentbox %q: %v\n%s", args, err, out)
		}
		return string(out)
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(paths.ConfigDir(), "config.toml"), fmt.Sprintf(`[image]
tag = %q
[session]
env = ["GITHUB_TOKEN", "HF_*", "!ABX_DENIED"]
`, e.image))
	for _, dir := range []string{root, other} {
		run("manage", dir)
	}
	probe := func(dir, want string) {
		t.Helper()
		out := run("exec", dir, "--", "/bin/sh", "-c",
			`printf 'SESSION_LISTS=%s:%s:%s:%s\n' "${GITHUB_TOKEN-unset}" "${HF_TOKEN-unset}" "${ABX_LOCAL_TOKEN-unset}" "${ABX_DENIED-unset}"`)
		if !strings.Contains(out, "SESSION_LISTS="+want+"\n") {
			t.Fatalf("workspace %s env: got %q, want %s", dir, out, want)
		}
	}
	probe(root, "config-e2e-global:config-e2e-prefix:unset:unset")
	before := e.only(root)
	write(grants.FilePath(root, "default"), fmt.Sprintf(`workspace = %q
[session]
env = ["!HF_*", "ABX_LOCAL_TOKEN", "ABX_DENIED"]
`, root))
	probe(root, "config-e2e-global:unset:config-e2e-local:unset")
	probe(other, "config-e2e-global:config-e2e-prefix:unset:unset")
	if after := e.only(root); after.ID != before.ID || after.GrantsDigest() != before.GrantsDigest() {
		t.Fatalf("list edit changed container or grant digest: before %s, after %s", before.ID, after.ID)
	}
}
