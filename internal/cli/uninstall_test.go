//go:build darwin || linux

package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/prompt"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// uninstallFixture is one managed workspace with a running container,
// a snapshot, HOME, proxy sidecar and networks, agentbox and foreign
// images, the HOME and an old shared volume, every host directory and a
// fake binary.
type uninstallFixture struct {
	root, id  string
	d         unitDocker
	bin       string
	mounted   bool
	unmounted bool
}

func newUninstallFixture(t *testing.T) *uninstallFixture {
	t.Helper()
	f := &uninstallFixture{}
	f.root, f.id = unitEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	f.d = newUnitDocker(t)
	withContainer(t, f.d, f.root, f.id)
	fakeHomes(t, homeEntry(f.root, f.id, 1000))
	stubRemoval(t)
	f.d.set(t, "proxy-ps", "proxycid\n")
	f.d.set(t, "networks", "net1\nnet2\n")
	f.d.set(t, "images", "ghcr.io/keithcoredumped/agentbox-base\te2-r5\t345740c068bb\nagentbox-base\tdev\t345740c068bb\n"+
		"ghcr.io/keithcoredumped/agentbox-env\te2-r5\tsha256:2\nubuntu\tlatest\tsha256:3\n"+
		"metacubex/mihomo\tv1.19.32\tsha256:4\nmetacubex/mihomo\tlatest\tsha256:5\n")
	f.d.set(t, "volumes", releaseVolume+"\nagentbox-home-default\n")
	f.bin = filepath.Join(t.TempDir(), "agentbox")
	os.WriteFile(f.bin, []byte("bin"), 0o755)
	oldSelf, oldUV, oldMounted := selfExecutable, unmountUVCache, uvCacheMounted
	selfExecutable = func() (string, error) { return f.bin, nil }
	unmountUVCache = func() error { f.unmounted = true; return nil }
	uvCacheMounted = func() bool { return f.mounted }
	t.Cleanup(func() { selfExecutable, unmountUVCache, uvCacheMounted = oldSelf, oldUV, oldMounted })
	for _, dir := range append(workspaceDirs(), shimRoot(), paths.ConfigDir()) {
		os.MkdirAll(dir, 0o700)
	}
	os.WriteFile(filepath.Join(home, ".zshrc"), []byte("export PATH=\""+paths.ShimDir()+":$PATH\"\n"), 0o600)
	return f
}

// changes lists the docker calls that modify anything.
func (f *uninstallFixture) changes() []string {
	var out []string
	for _, line := range strings.Split(f.d.log(), "\n") {
		for _, verb := range []string{"rm ", "image rm", "volume rm", "network rm", "image prune", "stop "} {
			if strings.HasPrefix(line, verb) {
				out = append(out, line)
			}
		}
	}
	return out
}

func (f *uninstallFixture) assertUnchanged(t *testing.T) {
	t.Helper()
	if c := f.changes(); len(c) != 0 {
		t.Fatalf("docker changes: %q", c)
	}
	for _, p := range append(workspaceDirs(), shimRoot(), paths.ConfigDir(), f.bin, grants.FilePath(f.root, workspace.DefaultProfile)) {
		if !fileExists(p) {
			t.Fatalf("%s removed", p)
		}
	}
	if f.unmounted {
		t.Fatal("uv cache unmounted")
	}
}

func holdSession(t *testing.T, id string) (execID string, release func()) {
	t.Helper()
	execID = strings.Repeat("e1", 16)
	lock := filepath.Join(paths.RunExecDir(paths.WorkspaceRunDir(id[:12], 1)), execID+".lock")
	unlock, err := fslock.Lock(lock)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(lock, []byte("claude\n"), 0o600)
	return execID, func() { unlock(); os.Remove(lock) }
}

func pendingUpgrade(t *testing.T, id string) {
	t.Helper()
	st, _ := envstate.Load(id)
	st.Operation = &envstate.Operation{Kind: envstate.OpUpgrade, Status: envstate.StatusFailed, Phase: envstate.PhaseMigrating}
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
}

// Stage 1 alone removes the program and keeps everything a reinstall
// needs to use the workspaces again.
func TestUninstallProgramOnlyKeepsData(t *testing.T) {
	f := newUninstallFixture(t)
	restore := prompt.SetNonInteractiveForTest()
	defer restore()
	var out, errb bytes.Buffer
	if code := Run([]string{"uninstall", "--yes"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
	if fileExists(f.bin) || fileExists(shimRoot()) {
		t.Fatal("program kept")
	}
	changes := strings.Join(f.changes(), "\n")
	for _, want := range []string{"rm -f proxycid", "network rm net1", "network rm net2"} {
		if !strings.Contains(changes, want) {
			t.Fatalf("missing %q:\n%s", want, changes)
		}
	}
	for _, kept := range []string{"cid1", "image rm", "volume rm"} {
		if strings.Contains(changes, kept) {
			t.Fatalf("stage 1 touched %q:\n%s", kept, changes)
		}
	}
	for _, d := range append(workspaceDirs(), paths.ConfigDir(), grants.FilePath(f.root, workspace.DefaultProfile), paths.EnvStateFile(f.id)) {
		if !fileExists(d) {
			t.Fatalf("%s removed by stage 1", d)
		}
	}
	if e, _ := workspace.Entries(); len(e) != 1 {
		t.Fatalf("registry %v", e)
	}
	if f.unmounted || strings.Contains(out.String(), "unmount the uv") {
		t.Fatalf("FUSE action without a mount:\n%s", out.String())
	}
	for _, want := range []string{"Kept 1 workspaces, HOME volume " + homes.VolumeName + ", 4 images", "agentbox uninstall --workspaces", "~/.zshrc:1:"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("stdout lacks %q:\n%s", want, out.String())
		}
	}
}

// Proxy networks that kept workspace containers use stay with stage 1
// and go with stage 2, after the containers.
func TestUninstallProxyNetworksFollowProxiedWorkspaces(t *testing.T) {
	t.Run("program only", func(t *testing.T) {
		f := newUninstallFixture(t)
		f.d.set(t, "proxied-ps", "cid1\n")
		restore := prompt.SetNonInteractiveForTest()
		defer restore()
		var out, errb bytes.Buffer
		if code := Run([]string{"uninstall", "--yes"}, &out, &errb); code != 0 {
			t.Fatalf("exit %d: %s", code, errb.String())
		}
		changes := strings.Join(f.changes(), "\n")
		if !strings.Contains(changes, "rm -f proxycid") || strings.Contains(changes, "network rm") {
			t.Fatalf("stage 1 with proxied workspaces:\n%s", changes)
		}
		if !strings.Contains(out.String(), "proxy networks, ") {
			t.Fatalf("kept networks not reported:\n%s", out.String())
		}
	})
	t.Run("with workspaces", func(t *testing.T) {
		f := newUninstallFixture(t)
		f.d.set(t, "proxied-ps", "cid1\n")
		restore := prompt.SetNonInteractiveForTest()
		defer restore()
		var out, errb bytes.Buffer
		if code := Run([]string{"uninstall", "--yes", "--workspaces"}, &out, &errb); code != 0 {
			t.Fatalf("exit %d: %s", code, errb.String())
		}
		log := f.d.log()
		ws, net := strings.Index(log, "rm -f cid1"), strings.Index(log, "network rm net1")
		if ws < 0 || net < ws {
			t.Fatalf("networks not removed after the workspace:\n%s", log)
		}
		if !strings.Contains(out.String(), "remove proxy networks (2, used by proxied workspace containers)") {
			t.Fatalf("listing:\n%s", out.String())
		}
	})
}

// Every stage selected removes all host state; only listed images go,
// each with --no-prune, followed by the dangling-image hint.
func TestUninstallAllStages(t *testing.T) {
	f := newUninstallFixture(t)
	f.mounted = true
	restore := prompt.SetNonInteractiveForTest()
	defer restore()
	var out, errb bytes.Buffer
	if code := Run([]string{"uninstall", "--yes", "--workspaces", "--delete-home", "--images", "--delete-config"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
	changes := f.changes()
	joined := strings.Join(changes, "\n")
	for _, want := range []string{"rm -f cid1", "rm -f proxycid", "network rm net1", "volume rm " + homes.VolumeName, "volume rm agentbox-home-default",
		"image rm --no-prune ghcr.io/keithcoredumped/agentbox-base:e2-r5", "image rm --no-prune agentbox-base:dev",
		"image rm --no-prune ghcr.io/keithcoredumped/agentbox-env:e2-r5", "image rm --no-prune metacubex/mihomo:v1.19.32"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q:\n%s", want, joined)
		}
	}
	for _, c := range changes {
		if strings.HasPrefix(c, "image rm") && !strings.HasPrefix(c, "image rm --no-prune ") {
			t.Fatalf("image removal without --no-prune: %q", c)
		}
	}
	if strings.Contains(joined, "ubuntu") || strings.Contains(joined, "mihomo:latest") {
		t.Fatalf("removed an unlisted image:\n%s", joined)
	}
	if strings.Contains(joined, "image prune") {
		t.Fatalf("pruned:\n%s", joined)
	}
	for _, p := range append(workspaceDirs(), shimRoot(), paths.ConfigDir(), f.bin, grants.FilePath(f.root, workspace.DefaultProfile)) {
		if fileExists(p) {
			t.Fatalf("%s kept", p)
		}
	}
	if !f.unmounted || !strings.Contains(out.String(), "unmount the uv shared cache view") {
		t.Fatalf("unmount=%v:\n%s", f.unmounted, out.String())
	}
	if !strings.Contains(out.String(), container.DanglingHint) || strings.Contains(out.String(), "Kept") {
		t.Fatalf("stdout:\n%s", out.String())
	}
	merged := "remove image agentbox-base:dev, ghcr.io/keithcoredumped/agentbox-base:e2-r5 (345740c068bb)"
	if strings.Count(out.String(), merged) != 1 {
		t.Fatalf("image actions not merged:\n%s", out.String())
	}
}

// Without a terminal the flags select the stages: missing --yes lists
// the selected stages and exits 2; HOME and images need --workspaces.
func TestUninstallNonTTYFlags(t *testing.T) {
	for _, tc := range []struct {
		args      []string
		code      int
		want, not []string
	}{
		{[]string{}, prompt.ExitNoTTY, []string{"1. Agentbox program", "remove proxy sidecar"}, []string{"unmanage", "remove image", "delete volume"}},
		{[]string{"--workspaces", "--images"}, prompt.ExitNoTTY, []string{"unmanage", "remove image agentbox-base:dev"}, []string{"delete volume", "4. Configuration"}},
		{[]string{"--delete-config"}, prompt.ExitNoTTY, []string{"4. Configuration"}, []string{"unmanage"}},
		{[]string{"--yes", "--delete-home"}, 2, []string{"need --workspaces"}, nil},
		{[]string{"--yes", "--images", "--delete-config"}, 2, []string{"need --workspaces"}, nil},
		{[]string{"--yes", "--bogus"}, 2, []string{"usage: agentbox uninstall [--dry-run]"}, nil},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			f := newUninstallFixture(t)
			restore := prompt.SetNonInteractiveForTest()
			defer restore()
			var out, errb bytes.Buffer
			if code := Run(append([]string{"uninstall"}, tc.args...), &out, &errb); code != tc.code {
				t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
			}
			for _, w := range tc.want {
				if !strings.Contains(errb.String(), w) {
					t.Fatalf("stderr lacks %q:\n%s", w, errb.String())
				}
			}
			for _, n := range tc.not {
				if strings.Contains(errb.String(), n) {
					t.Fatalf("stderr has %q:\n%s", n, errb.String())
				}
			}
			f.assertUnchanged(t)
		})
	}
}

// --yes selects only stage 1; each later stage needs its own flag.
func TestUninstallYesDeletesNoData(t *testing.T) {
	for _, tc := range []struct {
		flags                       []string
		ws, home, images, cfgDelete bool
	}{
		{[]string{"--workspaces"}, true, false, false, false},
		{[]string{"--workspaces", "--delete-home"}, true, true, false, false},
		{[]string{"--workspaces", "--images"}, true, false, true, false},
		{[]string{"--delete-config"}, false, false, false, true},
	} {
		t.Run(strings.Join(tc.flags, " "), func(t *testing.T) {
			f := newUninstallFixture(t)
			restore := prompt.SetNonInteractiveForTest()
			defer restore()
			var out, errb bytes.Buffer
			if code := Run(append([]string{"uninstall", "--yes"}, tc.flags...), &out, &errb); code != 0 {
				t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
			}
			changes := strings.Join(f.changes(), "\n")
			if strings.Contains(changes, "rm -f cid1") != tc.ws || fileExists(paths.StateDir()) == tc.ws {
				t.Fatalf("workspaces removed=%v:\n%s", !tc.ws, changes)
			}
			if strings.Contains(changes, "volume rm") != tc.home {
				t.Fatalf("HOME:\n%s", changes)
			}
			if strings.Contains(changes, "image rm --no-prune agentbox-base:dev") != tc.images || strings.Contains(out.String(), container.DanglingHint) != tc.images {
				t.Fatalf("images:\n%s\n%s", changes, out.String())
			}
			if fileExists(paths.ConfigDir()) == tc.cfgDelete {
				t.Fatal("config")
			}
		})
	}
}

// --dry-run needs no terminal, lists every stage with how it is
// enabled, asks nothing and changes nothing.
func TestUninstallDryRun(t *testing.T) {
	for _, mounted := range []bool{false, true} {
		t.Run(fmt.Sprintf("mounted=%v", mounted), func(t *testing.T) { dryRunAll(t, mounted) })
	}
	t.Run("blocked", func(t *testing.T) {
		// Without a terminal, blocked: still exit 0, reported, unchanged.
		f := newUninstallFixture(t)
		_, release := holdSession(t, f.id)
		defer release()
		pendingUpgrade(t, f.id)
		restore := prompt.SetNonInteractiveForTest()
		defer restore()
		var out, errb bytes.Buffer
		if code := Run([]string{"uninstall", "--dry-run"}, &out, &errb); code != 0 {
			t.Fatalf("exit %d: %s", code, errb.String())
		}
		for _, want := range []string{"Blocked: workspaces have active sessions", "Active sessions:", "Blocked: stage 2", "run `agentbox upgrade`", "Dry run: nothing changed."} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("dry run lacks %q:\n%s", want, out.String())
			}
		}
		f.assertUnchanged(t)
	})
}

func dryRunAll(t *testing.T, mounted bool) {
	f := newUninstallFixture(t)
	f.mounted = mounted
	restore := prompt.SetAnswersForTest("y\ny\ny\ny\ny\ny\n")
	var out, errb bytes.Buffer
	code := Run([]string{"uninstall", "--dry-run", "--yes", "--workspaces", "--delete-home", "--images", "--delete-config"}, &out, &errb)
	restore()
	if code != 0 || strings.Contains(errb.String(), "[y/N]") {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	for _, want := range []string{"1. Agentbox program (`Uninstall Agentbox?` or --yes)", "2. Workspaces (`Also remove 1 workspaces?` or --workspaces)",
		"2a. HOME (", "--delete-home; needs stage 2", "3. Images (", "--images; needs stage 2", "4. Configuration (", "--delete-config)",
		"unmanage " + f.root, "delete volume " + homes.VolumeName, "delete old shared HOME volume agentbox-home-default", "remove image metacubex/mihomo:v1.19.32",
		"Nothing blocks uninstall.", "Dry run: nothing changed."} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("dry run lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "unmount the uv shared cache view") != mounted {
		t.Fatalf("mounted=%v:\n%s", mounted, out.String())
	}
	f.assertUnchanged(t)
}

// In a terminal each stage is asked only after the one it depends on
// is selected; flags answer their question in advance.
func TestUninstallInteractiveStages(t *testing.T) {
	cfgQ := func() string { return "Also delete " + tildePath(paths.ConfigDir()) + "?" }
	for _, tc := range []struct {
		name, answers   string
		flags           []string
		code            int
		asked, notAsked []string
		ws, home, image bool
	}{
		{"decline", "n\n", nil, 1, []string{"Uninstall Agentbox?"}, []string{"Also remove"}, false, false, false},
		{"program only", "y\nn\nn\n", nil, 0, []string{"Uninstall Agentbox?", "Also remove 1 workspaces?", "cfg"}, []string{"every workspace HOME", "these images"}, false, false, false},
		{"workspaces and HOME", "y\ny\ny\nn\nn\nn\n", nil, 0, []string{"Also remove 1 workspaces?", "Also delete every workspace HOME?", "old shared HOME volumes agentbox-home-default?", "Also remove these images?", "cfg"}, nil, true, true, false},
		{"--yes skips stage 1", "n\nn\n", []string{"--yes"}, 0, []string{"Also remove 1 workspaces?", "cfg"}, []string{"Uninstall Agentbox?"}, false, false, false},
		{"flags answer", "y\nn\nn\nn\n", []string{"--workspaces", "--images"}, 0, []string{"Uninstall Agentbox?", "Also delete every workspace HOME?", "cfg"}, []string{"Also remove 1 workspaces?", "these images"}, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUninstallFixture(t)
			restore := prompt.SetAnswersForTest(tc.answers)
			defer restore()
			var out, errb bytes.Buffer
			if code := Run(append([]string{"uninstall"}, tc.flags...), &out, &errb); code != tc.code {
				t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
			}
			for _, q := range tc.asked {
				if q == "cfg" {
					q = cfgQ()
				}
				if !strings.Contains(errb.String(), q) {
					t.Fatalf("not asked %q:\n%s", q, errb.String())
				}
			}
			for _, q := range tc.notAsked {
				if strings.Contains(errb.String(), q) {
					t.Fatalf("asked %q:\n%s", q, errb.String())
				}
			}
			changes := strings.Join(f.changes(), "\n")
			if strings.Contains(changes, "rm -f cid1") != tc.ws || strings.Contains(changes, "volume rm "+homes.VolumeName) != tc.home || strings.Contains(changes, "image rm --no-prune agentbox-base:dev") != tc.image {
				t.Fatalf("changes:\n%s", changes)
			}
			if strings.Contains(changes, "volume rm agentbox-home-default") {
				t.Fatalf("old volume removed without its own yes:\n%s", changes)
			}
			if tc.code != 0 {
				f.assertUnchanged(t)
			}
		})
	}
}

// Active sessions block every stage; an unfinished journal blocks only
// stage 2, and is reported before the first question.
func TestUninstallBlockers(t *testing.T) {
	for _, flags := range [][]string{{"--yes"}, {"--yes", "--workspaces"}, {"--yes", "--delete-config"}} {
		t.Run("session "+strings.Join(flags, " "), func(t *testing.T) {
			f := newUninstallFixture(t)
			execID, release := holdSession(t, f.id)
			defer release()
			restore := prompt.SetNonInteractiveForTest()
			defer restore()
			var out, errb bytes.Buffer
			code := Run(append([]string{"uninstall"}, flags...), &out, &errb)
			if code != 1 || !strings.Contains(errb.String(), "Active sessions:") || !strings.Contains(errb.String(), execID[:12]) || strings.Contains(errb.String(), execID) {
				t.Fatalf("exit %d\n%s", code, errb.String())
			}
			f.assertUnchanged(t)
		})
	}
	t.Run("session terminal", func(t *testing.T) {
		f := newUninstallFixture(t)
		_, release := holdSession(t, f.id)
		defer release()
		restore := prompt.SetAnswersForTest("y\n")
		defer restore()
		var out, errb bytes.Buffer
		if code := Run([]string{"uninstall"}, &out, &errb); code != 1 || strings.Contains(errb.String(), "[y/N]") || !strings.Contains(errb.String(), "Active sessions:") {
			t.Fatalf("exit %d\n%s", code, errb.String())
		}
		f.assertUnchanged(t)
	})
	t.Run("journal with --workspaces", func(t *testing.T) {
		f := newUninstallFixture(t)
		pendingUpgrade(t, f.id)
		restore := prompt.SetNonInteractiveForTest()
		defer restore()
		var out, errb bytes.Buffer
		if code := Run([]string{"uninstall", "--yes", "--workspaces"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "run `agentbox upgrade`") {
			t.Fatalf("exit %d\n%s", code, errb.String())
		}
		f.assertUnchanged(t)
	})
	t.Run("journal program only", func(t *testing.T) {
		// Stage 1 alone proceeds and keeps the journal for a reinstall.
		f := newUninstallFixture(t)
		pendingUpgrade(t, f.id)
		restore := prompt.SetNonInteractiveForTest()
		defer restore()
		var out, errb bytes.Buffer
		if code := Run([]string{"uninstall", "--yes"}, &out, &errb); code != 0 || fileExists(f.bin) {
			t.Fatalf("exit %d\n%s", code, errb.String())
		}
		if st, _ := envstate.Load(f.id); st == nil || st.Operation == nil {
			t.Fatal("journal removed by stage 1")
		}
	})
	t.Run("journal terminal", func(t *testing.T) {
		// Reported before the first question; stage 2 is not offered.
		f := newUninstallFixture(t)
		pendingUpgrade(t, f.id)
		restore := prompt.SetAnswersForTest("y\nn\n")
		defer restore()
		var out, errb bytes.Buffer
		if code := Run([]string{"uninstall"}, &out, &errb); code != 0 {
			t.Fatalf("exit %d\n%s", code, errb.String())
		}
		j, q := strings.Index(errb.String(), "run `agentbox upgrade`"), strings.Index(errb.String(), "Uninstall Agentbox?")
		if j < 0 || q < j || strings.Contains(errb.String(), "Also remove 1 workspaces?") {
			t.Fatalf("stderr:\n%s", errb.String())
		}
		if strings.Contains(strings.Join(f.changes(), "\n"), "cid1") {
			t.Fatal("workspace removed")
		}
	})
	t.Run("unfinished create", func(t *testing.T) {
		f := newUninstallFixture(t)
		st, _ := envstate.Load(f.id)
		st.Operation = &envstate.Operation{Kind: envstate.OpCreate, Status: envstate.StatusFailed, Phase: envstate.PhaseCreating}
		if err := envstate.Save(f.id, st); err != nil {
			t.Fatal(err)
		}
		restore := prompt.SetNonInteractiveForTest()
		defer restore()
		var out, errb bytes.Buffer
		if code := Run([]string{"uninstall", "--yes", "--workspaces"}, &out, &errb); code != 0 || !strings.Contains(f.d.log(), "rm -f cid1") {
			t.Fatalf("exit %d\n%s%s", code, errb.String(), f.d.log())
		}
	})
}
