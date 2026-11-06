//go:build darwin || linux

package cli

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/prompt"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// unitDocker is a docker stub driven by files in dir: ps, inspect,
// snaps, snaplabels, images, volumes, volume, networks, proxy-ps,
// run-stderr. Every call is appended to dir/log.
type unitDocker struct{ dir string }

func newUnitDocker(t *testing.T) unitDocker {
	t.Helper()
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
%s
d=%q
echo "$*" >> "$d/log"
out() { [ -f "$d/$1" ] && "$cat" "$d/$1"; return 0; }
case "$1" in
  ps) case "$*" in *agentbox.role*) out proxy-ps ;; *) out ps ;; esac ;;
  inspect) out inspect ;;
  image)
    case "$2" in
      ls) case "$*" in *io.agentbox.snapshot=true*) out snaps ;; *Repository*) out images ;; esac ;;
      inspect) case "$*" in *Config.Labels*) out snaplabels ;; *.Created*) echo 2026-10-31T07:07:00Z ;; *{{.Id}}*) [ -f "$d/imageid" ] || { echo "Error: No such image" >&2; exit 1; }; out imageid ;; *) echo "Error: No such image" >&2; exit 1 ;; esac ;;
    esac ;;
  volume) case "$2" in ls) out volumes ;; inspect) [ -f "$d/volume" ] || { echo "Error: No such volume" >&2; exit 1; }; out volume ;; esac ;;
  run) [ -f "$d/run-stderr" ] && { out run-stderr >&2; exit 125; } ;;
  network) case "$2" in ls) out networks ;; esac ;;
esac
exit 0
`, testutil.ShellTools(t, "cat"), dir)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return unitDocker{dir}
}

// releaseVolume is the HOME volume of the release build; the
// agentbox_e2e_volume build selects homes.VolumeName instead.
const releaseVolume = "agentbox-homes-v1"

// scopedFixture makes a docker fixture model this build's managed
// resources: the acceptance build only discovers containers and snapshots
// labelled with its own HOME volume, so fixtures written for the release
// volume get that volume and label (as container.fakeDocker does).
func scopedFixture(s string) string {
	if homes.VolumeName == releaseVolume {
		return s
	}
	s = strings.ReplaceAll(s, releaseVolume, homes.VolumeName)
	return strings.ReplaceAll(s, `"Labels":{`, `"Labels":{"`+homes.LabelHomeVolume+`":"`+homes.VolumeName+`",`)
}

func (d unitDocker) set(t *testing.T, name, content string) {
	t.Helper()
	content = scopedFixture(content)
	if name == "snaplabels" && homes.VolumeName != releaseVolume {
		content = strings.Replace(content, "{", `{"`+homes.LabelHomeVolume+`":"`+homes.VolumeName+`",`, 1)
	}
	if err := os.WriteFile(filepath.Join(d.dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (d unitDocker) log() string {
	b, _ := os.ReadFile(filepath.Join(d.dir, "log"))
	return string(b)
}

// unitEnv isolates host state and returns a managed workspace.
func unitEnv(t *testing.T) (root, id string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root = testutil.CanonicalTempDir(t)
	if _, err := workspace.Manage(root, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	if _, _, err := grants.Init(root, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	return root, workspace.ID(root, workspace.DefaultProfile)
}

func fakeHomes(t *testing.T, entries ...homes.Entry) {
	t.Helper()
	old := listHomeEntries
	listHomeEntries = func(string) ([]homes.Entry, error) { return entries, nil }
	t.Cleanup(func() { listHomeEntries = old })
}

func homeEntry(root, id string, bytes int64) homes.Entry {
	return homes.Entry{ID: id, Home: true, Bytes: bytes, Identity: homes.NewIdentity(root, workspace.DefaultProfile, id)}
}

// withContainer seeds one running container, a snapshot and the state
// that names it active.
func withContainer(t *testing.T, d unitDocker, root, id string) string {
	t.Helper()
	name := workspace.ContainerName(root, workspace.DefaultProfile)
	d.set(t, "ps", "cid1\n")
	d.set(t, "inspect", fmt.Sprintf(`[{"Id":"cid1","Created":"2026-10-31T07:07:00Z","Name":"/%s","State":{"Status":"running"},"Config":{"Labels":{"agentbox.managed":"true","agentbox.schema":"2","agentbox.generation":"1","agentbox.run-serial":"1","agentbox.workspace-id":%q,"agentbox.workspace":%q,"agentbox.profile":"default"}}}]`, name, id, root))
	d.set(t, "snaps", "sha256:"+strings.Repeat("ab", 32)+"\n")
	d.set(t, "snaplabels", fmt.Sprintf(`{"io.agentbox.snapshot":"true","agentbox.managed":"true","agentbox.workspace-id":%q}`, id))
	if err := envstate.SeedActive(id, "cid1", name, 1); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.RunExecDir(paths.WorkspaceRunDir(id[:12], 1)), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{paths.MaintainLock(id), paths.ProvisionLock(id)} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return name
}

func stubRemoval(t *testing.T) *[]string {
	t.Helper()
	var calls []string
	oldH := removeHome
	removeHome = func(image, id string) error { calls = append(calls, "home "+id); return nil }
	t.Cleanup(func() { removeHome = oldH })
	return &calls
}

func TestManageDefersCreationAndAsksOnTerminal(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	var started []string
	old := startWorkspace
	startWorkspace = func(root, profile, image string, w io.Writer) (*container.Info, bool, error) {
		started = append(started, root)
		return &container.Info{}, true, nil
	}
	t.Cleanup(func() { startWorkspace = old })

	for _, tc := range []struct {
		answers string
		tty     bool
		create  bool
	}{{"", false, false}, {"\n", true, false}, {"y\n", true, true}} {
		root := testutil.CanonicalTempDir(t)
		var restore func()
		if tc.tty {
			restore = prompt.SetAnswersForTest(tc.answers)
		} else {
			restore = prompt.SetNonInteractiveForTest()
		}
		started = nil
		var out, errb bytes.Buffer
		code := Run([]string{"manage", root}, &out, &errb)
		restore()
		if code != 0 {
			t.Fatalf("manage exit %d: %s", code, errb.String())
		}
		id := workspace.ID(root, workspace.DefaultProfile)
		want := fmt.Sprintf("Managed %s (id %s)\nGrant: %s\nThe container is created on the first claude/codex/grok or `agentbox exec` run;\nedit the grant before then (agentbox grant edit) to add mounts or devices.\n",
			root, id[:12], tildePath(grants.FilePath(root, workspace.DefaultProfile)))
		if out.String() != want {
			t.Fatalf("stdout:\n%s\nwant:\n%s", out.String(), want)
		}
		asked := strings.Contains(errb.String(), "Create the container now? [y/N]")
		if asked != tc.tty || (len(started) == 1) != tc.create {
			t.Fatalf("tty=%v answers=%q: asked=%v started=%v stderr=%s", tc.tty, tc.answers, asked, started, errb.String())
		}
	}
}

// Sessions refuse the create journal a failed "create now" leaves, so
// manage points at reset for the managed path instead.
func TestManageCreateFailurePointsAtReset(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	old := startWorkspace
	startWorkspace = func(root, profile, image string, w io.Writer) (*container.Info, bool, error) {
		return nil, false, errors.New("ensure-user: boom")
	}
	t.Cleanup(func() { startWorkspace = old })
	root := testutil.CanonicalTempDir(t)
	restore := prompt.SetAnswersForTest("y\n")
	var out, errb bytes.Buffer
	code := Run([]string{"manage", root}, &out, &errb)
	restore()
	want := "Agentbox: cannot create the container: ensure-user: boom\nThe workspace stays managed; run `agentbox reset " + tildePath(root) + "` to retry.\n"
	if code != 1 || !strings.HasSuffix(errb.String(), want) {
		t.Fatalf("exit %d:\n%s", code, errb.String())
	}
}

func TestListStatesAndHomeOnly(t *testing.T) {
	root, id := unitEnv(t)
	d := newUnitDocker(t)
	_ = d
	gone := "/no/such/abx-gone"
	goneID := workspace.ID(gone, workspace.DefaultProfile)
	fakeHomes(t, homeEntry(root, id, 88_000_000), homeEntry(gone, goneID, 1200))
	var out, errb bytes.Buffer
	if code := Run([]string{"list"}, &out, &errb); code != 0 {
		t.Fatalf("list %d: %s", code, errb.String())
	}
	rows := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(rows) != 3 || !strings.HasPrefix(rows[0], "WORKSPACE") || !strings.Contains(rows[0], "ID") || !strings.Contains(rows[0], "STATE") ||
		!strings.Contains(rows[0], "ENV") || !strings.Contains(rows[0], "HOME") || !strings.Contains(rows[0], "NOTE") {
		t.Fatalf("list:\n%s", out.String())
	}
	if !strings.Contains(rows[1], root) || !strings.Contains(rows[1], id[:12]) || !strings.Contains(rows[1], "not created") || !strings.Contains(rows[1], "88 MB") {
		t.Fatalf("managed row: %q", rows[1])
	}
	if !strings.Contains(rows[2], gone) || !strings.Contains(rows[2], "home only") || !strings.Contains(rows[2], "path missing") || !strings.Contains(rows[2], "1.2 kB") {
		t.Fatalf("home-only row: %q", rows[2])
	}
	if strings.Contains(out.String(), id) || strings.Contains(out.String(), "default") {
		t.Fatalf("list shows a full ID or the profile:\n%s", out.String())
	}
}

// A configured image missing locally: list does not pull it for the
// HOME helper, prints one line naming the image, and still prints the
// table with HOME unknown. With a container present the line points at
// upgrade; when no workspace has a container yet the first session pulls
// the image, so the line names that instead of upgrade.
func TestListMissingImageDoesNotPull(t *testing.T) {
	for _, created := range []bool{false, true} {
		t.Run(fmt.Sprintf("created=%v", created), func(t *testing.T) {
			root, id := unitEnv(t)
			d := newUnitDocker(t)
			d.set(t, "volume", `[{"Name":"agentbox-homes-v1","Labels":{"agentbox.managed":"true","agentbox.home-layout":"shared-volume-subpath-v1","agentbox.created-by":"agentbox"}}]`)
			d.set(t, "run-stderr", "Unable to find image 'img' locally\ndocker: Error response from daemon: connection refused\n\nRun 'docker run --help' for more information\n")
			if created {
				withContainer(t, d, root, id)
			}
			var out, errb bytes.Buffer
			if code := Run([]string{"list"}, &out, &errb); code != 0 {
				t.Fatalf("list %d: %s", code, errb.String())
			}
			image := config.Default().Image.Ref()
			want := "Agentbox: HOME sizes unknown: image " + image + " is not present locally; it is pulled when a container is created on the first claude/codex/grok or `agentbox exec` run\n"
			if created {
				want = "Agentbox: cannot read HOME volume: image " + image + " is not present locally; run `agentbox upgrade` to pull it\n"
			}
			if errb.String() != want {
				t.Fatalf("stderr = %q, want %q", errb.String(), want)
			}
			if strings.Contains(d.log(), "run ") {
				t.Fatalf("list ran a helper container:\n%s", d.log())
			}
			rows := strings.Split(strings.TrimSpace(out.String()), "\n")
			if len(rows) != 2 || !strings.Contains(rows[1], root) || !strings.Contains(rows[1], id[:12]) || !strings.Contains(rows[1], " ? ") && !strings.HasSuffix(rows[1], " ?") {
				t.Fatalf("list:\n%s", out.String())
			}
		})
	}
}

// A create journal left by an earlier Agentbox version next to its
// half-made generation-named container: list names only the journal's
// command (reset, as status and sessions do), not upgrade for the old
// container; reset replaces that container when it finishes the create.
func TestListUnfinishedCreateNamesOneCommand(t *testing.T) {
	root, id := unitEnv(t)
	d := newUnitDocker(t)
	fakeHomes(t, homeEntry(root, id, 0))
	legacy := fmt.Sprintf("crj-managed-%s-g1", id[:12])
	d.set(t, "ps", "cid1\n")
	d.set(t, "inspect", fmt.Sprintf(`[{"Id":"cid1","Created":"2026-10-31T07:07:00Z","Name":"/%s","State":{"Status":"created"},"Config":{"Labels":{"agentbox.managed":"true","agentbox.generation":"1","agentbox.workspace-id":%q,"agentbox.workspace":%q,"agentbox.profile":"default"}}}]`, legacy, id, root))
	if err := envstate.Save(id, &envstate.File{Operation: &envstate.Operation{
		Kind: envstate.OpCreate, Status: envstate.StatusInProgress, Phase: envstate.PhaseCreating,
		CandidateGeneration: 1, CandidateName: legacy,
	}}); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"list"}, &out, &errb); code != 0 {
		t.Fatalf("list %d: %s", code, errb.String())
	}
	rows := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(rows) != 2 || !strings.Contains(rows[1], "not created") || !strings.HasSuffix(rows[1], "unfinished create (agentbox reset)") ||
		strings.Contains(out.String(), "upgrade") {
		t.Fatalf("list:\n%s\nstderr: %s", out.String(), errb.String())
	}
}

// exec refused by an unfinished create names reset/unmanage in the cause
// and adds no `agentbox doctor` hint: one next step.
func TestExecUnfinishedCreateHasNoDoctorHint(t *testing.T) {
	root, id := unitEnv(t)
	newUnitDocker(t)
	if err := envstate.Save(id, &envstate.File{Operation: &envstate.Operation{
		Kind: envstate.OpCreate, Status: envstate.StatusInProgress, Phase: envstate.PhaseCreating,
	}}); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := Run([]string{"exec", root, "--", "true"}, &out, &errb)
	if code != 92 || !strings.Contains(errb.String(), "cause: unfinished create operation") ||
		!strings.Contains(errb.String(), "agentbox reset") || !strings.Contains(errb.String(), "agentbox unmanage") ||
		strings.Contains(errb.String(), "hint:") || strings.Contains(errb.String(), "agentbox doctor") {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
}

// --delete-home names the HOME by its 12-char ID in the confirmation.
func TestUnmanageDeleteHomeShowsShortID(t *testing.T) {
	root, id := unitEnv(t)
	d := newUnitDocker(t)
	withContainer(t, d, root, id)
	fakeHomes(t, homeEntry(root, id, 1000))
	stubRemoval(t)
	defer prompt.SetNonInteractiveForTest()()
	var out, errb bytes.Buffer
	if code := Run([]string{"unmanage", root, "--delete-home"}, &out, &errb); code != prompt.ExitNoTTY {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
	if !strings.Contains(errb.String(), "HOME       delete HOME of workspace "+id[:12]+" in "+homes.VolumeName) ||
		strings.Contains(out.String()+errb.String(), id) {
		t.Fatalf("output:\n%s%s", out.String(), errb.String())
	}
}

func TestUnmanageWithoutTerminalNeedsYes(t *testing.T) {
	root, id := unitEnv(t)
	d := newUnitDocker(t)
	name := withContainer(t, d, root, id)
	fakeHomes(t, homeEntry(root, id, 5_000_000))
	calls := stubRemoval(t)
	defer prompt.SetNonInteractiveForTest()()
	var out, errb bytes.Buffer
	if code := Run([]string{"unmanage", root}, &out, &errb); code != prompt.ExitNoTTY {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
	for _, want := range []string{"rerun with --yes", "container  " + name, "image      " + strings.Repeat("ab", 6), "grant      ", "registry   " + root} {
		if !strings.Contains(errb.String(), want) {
			t.Fatalf("stderr missing %q:\n%s", want, errb.String())
		}
	}
	if strings.Contains(d.log(), "rm -f") || len(*calls) != 0 {
		t.Fatalf("removed without confirmation: %s %v", d.log(), *calls)
	}
	if entries, _ := workspace.Entries(); len(entries) != 1 {
		t.Fatal("registry changed")
	}
}

func TestUnmanageRemovesEverythingAndKeepsHome(t *testing.T) {
	root, id := unitEnv(t)
	d := newUnitDocker(t)
	withContainer(t, d, root, id)
	fakeHomes(t, homeEntry(root, id, 88_000_000))
	calls := stubRemoval(t)
	grantPath := grants.FilePath(root, workspace.DefaultProfile)
	var out, errb bytes.Buffer
	if code := Run([]string{"unmanage", root, "--yes"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
	for _, want := range []string{"Workspace " + root + " (id " + id[:12] + ")", "Will remove:", "HOME (88 MB of Claude/Codex/Grok history and logins) is kept",
		"To back it up first: agentbox export", "docker volume prune", "HOME kept: `agentbox manage"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("stdout missing %q:\n%s", want, out.String())
		}
	}
	log := d.log()
	if !strings.Contains(log, "rm -f cid1") || !strings.Contains(log, "image rm sha256:"+strings.Repeat("ab", 32)) {
		t.Fatalf("docker calls:\n%s", log)
	}
	for _, p := range []string{grantPath, paths.WorkspaceRunRoot(id[:12]), paths.EnvStateFile(id), paths.MaintainLock(id), paths.ProvisionLock(id)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s still exists: %v", p, err)
		}
	}
	if entries, _ := workspace.Entries(); len(entries) != 0 {
		t.Fatalf("registry kept: %v", entries)
	}
	if len(*calls) != 0 {
		t.Fatalf("--yes deleted HOME: %v", *calls)
	}
}

func TestUnmanageInteractiveHomeChoice(t *testing.T) {
	for _, tc := range []struct {
		answers    string
		flags      []string
		code       int
		removed    bool
		deleteHome bool
	}{
		{"n\n", nil, 1, false, false},
		{"y\n\n", nil, 0, true, false},
		{"y\ny\n", nil, 0, true, true},
		{"y\n", []string{"--delete-home"}, 0, true, true},
	} {
		t.Run(tc.answers+strings.Join(tc.flags, ""), func(t *testing.T) {
			root, id := unitEnv(t)
			d := newUnitDocker(t)
			withContainer(t, d, root, id)
			fakeHomes(t, homeEntry(root, id, 1000))
			calls := stubRemoval(t)
			restore := prompt.SetAnswersForTest(tc.answers)
			var out, errb bytes.Buffer
			code := Run(append([]string{"unmanage", root}, tc.flags...), &out, &errb)
			restore()
			if code != tc.code {
				t.Fatalf("%q: exit %d: %s%s", tc.answers, code, out.String(), errb.String())
			}
			if strings.Contains(d.log(), "rm -f cid1") != tc.removed || (len(*calls) == 1) != tc.deleteHome {
				t.Fatalf("%q %v: removed=%v home=%v\n%s", tc.answers, tc.flags, strings.Contains(d.log(), "rm -f cid1"), *calls, errb.String())
			}
			asksHome := strings.Contains(errb.String(), "Also delete HOME? [y/N]")
			if asksHome != (tc.removed && len(tc.flags) == 0) {
				t.Fatalf("%q %v: HOME question asked=%v\n%s", tc.answers, tc.flags, asksHome, errb.String())
			}
		})
	}
}

func TestUnmanageRefusesActiveSessionAndJournal(t *testing.T) {
	root, id := unitEnv(t)
	d := newUnitDocker(t)
	withContainer(t, d, root, id)
	fakeHomes(t)
	stubRemoval(t)
	execID := strings.Repeat("e1", 16)
	lock := filepath.Join(paths.RunExecDir(paths.WorkspaceRunDir(id[:12], 1)), execID+".lock")
	unlock, err := fslock.Lock(lock)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(lock, []byte("claude\n"), 0o600)
	var out, errb bytes.Buffer
	code := Run([]string{"unmanage", root, "--yes"}, &out, &errb)
	unlock()
	if code != 1 || !strings.Contains(errb.String(), "Active sessions:") || !strings.Contains(errb.String(), "claude") ||
		!strings.Contains(errb.String(), execID[:12]) || strings.Contains(errb.String(), execID) {
		t.Fatalf("active session: exit %d\n%s", code, errb.String())
	}
	os.Remove(lock)

	st, _ := envstate.Load(id)
	st.Operation = &envstate.Operation{Kind: envstate.OpUpgrade, Status: envstate.StatusFailed, Phase: envstate.PhaseMigrating}
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	errb.Reset()
	if code := Run([]string{"unmanage", root, "--yes"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "run `agentbox upgrade`") || !strings.Contains(errb.String(), "journal") {
		t.Fatalf("journal: exit %d\n%s", code, errb.String())
	}
	if strings.Contains(d.log(), "rm -f") {
		t.Fatalf("removed despite refusal:\n%s", d.log())
	}
}

// A deterministic create failure (ensure-user) leaves a create journal
// and possibly a half-created container; unmanage removes both instead
// of asking to finish the create.
func TestUnmanageRemovesFailedCreate(t *testing.T) {
	for _, flags := range [][]string{{"--yes"}, {"--yes", "--delete-home"}} {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			root, id := unitEnv(t)
			d := newUnitDocker(t)
			name := workspace.ContainerName(root, workspace.DefaultProfile)
			d.set(t, "ps", "cid1\n")
			d.set(t, "inspect", fmt.Sprintf(`[{"Id":"cid1","Created":"2026-10-31T07:07:00Z","Name":"/%s","State":{"Status":"created"},"Config":{"Labels":{"agentbox.managed":"true","agentbox.schema":"2","agentbox.generation":"1","agentbox.run-serial":"1","agentbox.workspace-id":%q,"agentbox.workspace":%q,"agentbox.profile":"default"}}}]`, name, id, root))
			if err := envstate.Save(id, &envstate.File{Operation: &envstate.Operation{
				Kind: envstate.OpCreate, Status: envstate.StatusFailed, Phase: envstate.PhaseCreating,
				CandidateGeneration: 1, CandidateName: name,
				Error: `ensure-user: agentbox-exec: --ensure-user: username "alice" already exists`,
			}}); err != nil {
				t.Fatal(err)
			}
			fakeHomes(t, homeEntry(root, id, 1000))
			calls := stubRemoval(t)
			grant := grants.FilePath(root, workspace.DefaultProfile)

			var out, errb bytes.Buffer
			if code := Run(append([]string{"unmanage", "--id", id[:12]}, flags...), &out, &errb); code != 0 {
				t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
			}
			for _, want := range []string{"container  " + name + "  stopped", "state      unfinished create (failed, creating)", "registry   " + root} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("preview lacks %q:\n%s", want, out.String())
				}
			}
			if !strings.Contains(d.log(), "rm -f cid1") {
				t.Fatalf("half-created container kept:\n%s", d.log())
			}
			if st, err := envstate.Load(id); err != nil || st != nil {
				t.Fatalf("state left: %+v %v", st, err)
			}
			if fileExists(grant) {
				t.Fatal("grant kept")
			}
			if e, _ := workspace.Entries(); len(e) != 0 {
				t.Fatalf("registry %v", e)
			}
			if deleteHome := len(flags) == 2; (len(*calls) == 1) != deleteHome {
				t.Fatalf("HOME removal %v with %v", *calls, flags)
			}
		})
	}
}

func TestUnmanageByIDPrefixAfterPathRemoved(t *testing.T) {
	root, id := unitEnv(t)
	d := newUnitDocker(t)
	withContainer(t, d, root, id)
	fakeHomes(t, homeEntry(root, id, 1000))
	calls := stubRemoval(t)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	// The literal path still names the workspace.
	if code := Run([]string{"unmanage", root, "--yes"}, &out, &errb); code != 0 {
		t.Fatalf("literal path: exit %d: %s%s", code, out.String(), errb.String())
	}
	d.set(t, "ps", "")
	d.set(t, "snaps", "")
	// The kept HOME is now `home only` and --id prefix deletes it.
	out.Reset()
	if code := Run([]string{"list"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "home only") {
		t.Fatalf("list: %s", out.String())
	}
	errb.Reset()
	if code := Run([]string{"unmanage", "--id", id[:12], "--yes"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "--delete-home") {
		t.Fatalf("home only without --delete-home: exit %d %s", code, errb.String())
	}
	if code := Run([]string{"unmanage", "--id", id[:8], "--yes", "--delete-home"}, &out, &errb); code != 0 || len(*calls) != 1 || (*calls)[0] != "home "+id {
		t.Fatalf("home only delete: exit %d %v %s", code, *calls, errb.String())
	}
}

func TestUnmanageIDPrefixAmbiguous(t *testing.T) {
	unitEnv(t)
	newUnitDocker(t)
	// Two HOME entries sharing a prefix.
	a := "abcdef" + strings.Repeat("0", 58)
	b := "abcdef" + strings.Repeat("1", 58)
	fakeHomes(t, homes.Entry{ID: a, Home: true}, homes.Entry{ID: b, Home: true})
	var out, errb bytes.Buffer
	if code := Run([]string{"unmanage", "--id", "abcdef"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "ambiguous") ||
		!strings.Contains(errb.String(), a[:12]) || !strings.Contains(errb.String(), b[:12]) || strings.Contains(errb.String(), a[:13]) {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
}

// tarOf builds a helper-format HOME tar: <id>/identity.json, <id>/home/f.
func helperTar(t *testing.T, id, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range []struct{ name, body string }{{id + "/identity.json", "{}"}, {id + "/home/f", content}} {
		tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o600, Size: int64(len(f.body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(f.body))
	}
	tw.Close()
	return buf.Bytes()
}

func TestExportImportRoundTrip(t *testing.T) {
	root, id := unitEnv(t)
	d := newUnitDocker(t)
	grantPath := grants.FilePath(root, workspace.DefaultProfile)
	grantBody, _ := os.ReadFile(grantPath)
	fakeHomes(t, homeEntry(root, id, 10))
	oldE, oldI, oldT, oldS := exportHome, importHome, isTerminal, stdin
	t.Cleanup(func() { exportHome, importHome, isTerminal, stdin = oldE, oldI, oldT, oldS })
	isTerminal = func(any) bool { return false }
	exportHome = func(image, got string, w io.Writer) error {
		_, err := w.Write(helperTar(t, got, "history"))
		return err
	}
	var imported []byte
	importHome = func(image string, r io.Reader, replaceID string) (string, error) {
		b, err := io.ReadAll(r)
		imported = b
		return id, err
	}
	var archive, errb bytes.Buffer
	if code := Run([]string{"export", root}, &archive, &errb); code != 0 {
		t.Fatalf("export %d: %s", code, errb.String())
	}
	// Unmanage removes registry and grant; HOME is kept.
	stubRemoval(t)
	var out bytes.Buffer
	if code := Run([]string{"unmanage", root, "--yes"}, &out, &errb); code != 0 {
		t.Fatalf("unmanage %d: %s", code, errb.String())
	}
	fakeHomes(t) // as if deleted with --delete-home
	stdin = bytes.NewReader(archive.Bytes())
	if code := Run([]string{"import"}, &out, &errb); code != 0 {
		t.Fatalf("import %d: %s", code, errb.String())
	}
	if got, _ := os.ReadFile(grantPath); !bytes.Equal(got, grantBody) {
		t.Fatalf("grant not restored:\n%s", got)
	}
	if entries, _ := workspace.Entries(); len(entries) != 1 {
		t.Fatalf("not registered: %v", entries)
	}
	tr := tar.NewReader(bytes.NewReader(imported))
	var names []string
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if strings.Join(names, ",") != id+"/identity.json,"+id+"/home/f" {
		t.Fatalf("helper received %v", names)
	}

	// An existing HOME needs --replace, which needs confirmation.
	fakeHomes(t, homeEntry(root, id, 10))
	stdin = bytes.NewReader(archive.Bytes())
	errb.Reset()
	if code := Run([]string{"import"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "--replace") {
		t.Fatalf("existing HOME: %d %s", code, errb.String())
	}
	restore := prompt.SetNonInteractiveForTest()
	stdin = bytes.NewReader(archive.Bytes())
	code := Run([]string{"import", "--replace"}, &out, &errb)
	restore()
	if code != prompt.ExitNoTTY {
		t.Fatalf("--replace without tty: %d %s", code, errb.String())
	}
	// Running containers must be rejected before requesting confirmation.
	withContainer(t, d, root, id)
	inspect, _ := os.ReadFile(filepath.Join(d.dir, "inspect"))
	d.set(t, "inspect", strings.Replace(string(inspect), `"agentbox.workspace-id":`, fmt.Sprintf(`"agentbox.home-id":%q,"agentbox.workspace-id":`, id), 1))
	stdin = bytes.NewReader(archive.Bytes())
	errb.Reset()
	restore = prompt.SetNonInteractiveForTest()
	code = Run([]string{"import", "--replace"}, &out, &errb)
	restore()
	if code != 1 || strings.Contains(errb.String(), "Replace HOME?") || !strings.Contains(errb.String(), "running") {
		t.Fatalf("running replace must fail before prompt: %d %s", code, errb.String())
	}
}

func TestImportRefusesOtherPath(t *testing.T) {
	root, id := unitEnv(t)
	newUnitDocker(t)
	fakeHomes(t, homeEntry(root, id, 10))
	oldE, oldT, oldS := exportHome, isTerminal, stdin
	t.Cleanup(func() { exportHome, isTerminal, stdin = oldE, oldT, oldS })
	isTerminal = func(any) bool { return false }
	exportHome = func(image, got string, w io.Writer) error { _, err := w.Write(helperTar(t, got, "x")); return err }
	var archive, errb bytes.Buffer
	if code := Run([]string{"export", root}, &archive, &errb); code != 0 {
		t.Fatalf("export %d: %s", code, errb.String())
	}
	// The original path disappears; import must not pick another one.
	os.RemoveAll(root)
	stdin = bytes.NewReader(archive.Bytes())
	var out bytes.Buffer
	if code := Run([]string{"import"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "original path") {
		t.Fatalf("import elsewhere: %d %s", code, errb.String())
	}
	stdin = strings.NewReader("not a tar")
	errb.Reset()
	if code := Run([]string{"import"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "not an `agentbox export` archive") {
		t.Fatalf("garbage: %d %s", code, errb.String())
	}
}

func TestUninstallRemovesHostState(t *testing.T) {
	root, id := unitEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	d := newUnitDocker(t)
	withContainer(t, d, root, id)
	fakeHomes(t, homeEntry(root, id, 1000))
	stubRemoval(t)
	d.set(t, "proxy-ps", "proxycid\n")
	d.set(t, "networks", "net1\nnet2\n")
	d.set(t, "images", "ghcr.io/keithcoredumped/agentbox-base\te2-r5\t345740c068bb\nagentbox-base\tdev\t345740c068bb\nghcr.io/keithcoredumped/agentbox-env\te2-r5\tsha256:2\nubuntu\tlatest\tsha256:3\n")
	d.set(t, "volumes", "agentbox-homes-v1\nagentbox-home-default\n")
	bin := filepath.Join(t.TempDir(), "agentbox")
	os.WriteFile(bin, []byte("bin"), 0o755)
	oldSelf, oldUV := selfExecutable, unmountUVCache
	selfExecutable = func() (string, error) { return bin, nil }
	unmounted := false
	unmountUVCache = func() error { unmounted = true; return nil }
	t.Cleanup(func() { selfExecutable, unmountUVCache = oldSelf, oldUV })
	for _, dir := range append(uninstallDirs(), paths.ConfigDir()) {
		os.MkdirAll(dir, 0o700)
	}
	os.WriteFile(filepath.Join(home, ".zshrc"), []byte("export PATH=\""+paths.ShimDir()+":$PATH\"\n"), 0o600)

	var out, errb bytes.Buffer
	restore := prompt.SetNonInteractiveForTest()
	if code := Run([]string{"uninstall"}, &out, &errb); code != prompt.ExitNoTTY {
		t.Fatalf("no tty: %d %s", code, errb.String())
	}
	restore()
	if _, err := os.Stat(bin); err != nil {
		t.Fatal("binary removed without confirmation")
	}
	// Tags sharing an image ID are one action, in the summary and in the
	// no-TTY refusal.
	merged := "remove image agentbox-base:dev, ghcr.io/keithcoredumped/agentbox-base:e2-r5 (345740c068bb)"
	if strings.Count(out.String(), merged) != 1 || strings.Count(errb.String(), merged) != 1 || strings.Contains(out.String()+errb.String(), "remove image agentbox-base:dev\n") {
		t.Fatalf("image actions not merged:\n%s%s", out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := Run([]string{"uninstall", "--yes"}, &out, &errb); code != 0 {
		t.Fatalf("uninstall %d: %s%s", code, out.String(), errb.String())
	}
	log := d.log()
	for _, want := range []string{"rm -f cid1", "rm -f proxycid", "network rm net1", "network rm net2", "image rm ghcr.io/keithcoredumped/agentbox-base:e2-r5", "image rm agentbox-base:dev", "image rm ghcr.io/keithcoredumped/agentbox-env:e2-r5"} {
		if !strings.Contains(log, want) {
			t.Fatalf("docker log missing %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "ubuntu") || strings.Contains(log, "volume rm") {
		t.Fatalf("removed foreign image or a HOME volume without --delete-home:\n%s", log)
	}
	for _, dir := range uninstallDirs() {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("%s kept", dir)
		}
	}
	if _, err := os.Stat(paths.ConfigDir()); err != nil {
		t.Fatal("config removed without --delete-config")
	}
	if _, err := os.Stat(bin); !os.IsNotExist(err) {
		t.Fatal("binary kept")
	}
	if !unmounted || !strings.Contains(out.String(), "~/.zshrc:1:") {
		t.Fatalf("unmount=%v stdout:\n%s", unmounted, out.String())
	}
}

func TestUninstallDeleteHomeRemovesVolumes(t *testing.T) {
	unitEnv(t)
	t.Setenv("HOME", t.TempDir())
	d := newUnitDocker(t)
	fakeHomes(t)
	d.set(t, "volumes", "agentbox-homes-v1\nagentbox-home-default\n")
	bin := filepath.Join(t.TempDir(), "agentbox")
	os.WriteFile(bin, nil, 0o755)
	oldSelf, oldUV := selfExecutable, unmountUVCache
	selfExecutable = func() (string, error) { return bin, nil }
	unmountUVCache = func() error { return nil }
	t.Cleanup(func() { selfExecutable, unmountUVCache = oldSelf, oldUV })
	var out, errb bytes.Buffer
	if code := Run([]string{"uninstall", "--yes", "--delete-home", "--delete-config"}, &out, &errb); code != 0 {
		t.Fatalf("uninstall %d: %s", code, errb.String())
	}
	if log := d.log(); !strings.Contains(log, "volume rm "+homes.VolumeName) || !strings.Contains(log, "volume rm agentbox-home-default") {
		t.Fatalf("volumes kept:\n%s", log)
	}
	if _, err := os.Stat(paths.ConfigDir()); !os.IsNotExist(err) {
		t.Fatal("config kept with --delete-config")
	}
}

func TestHomeOnlyDeletePreviewUsesShortID(t *testing.T) {
	root, id := unitEnv(t)
	newUnitDocker(t)
	fakeHomes(t, homeEntry(root, id, 10))
	if _, err := workspace.Unmanage(root); err != nil {
		t.Fatal(err)
	}
	restore := prompt.SetNonInteractiveForTest()
	defer restore()
	var out, errb bytes.Buffer
	code := Run([]string{"unmanage", "--id", id[:8]}, &out, &errb)
	if code != prompt.ExitNoTTY || strings.Contains(errb.String(), id) || !strings.Contains(errb.String(), id[:12]) {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
}

func TestMaintenanceFailureListsActiveSessions(t *testing.T) {
	root, id := unitEnv(t)
	d := newUnitDocker(t)
	withContainer(t, d, root, id)
	execID := strings.Repeat("e1", 16)
	lock := filepath.Join(paths.RunExecDir(paths.WorkspaceRunDir(id[:12], 1)), execID+".lock")
	unlock, err := fslock.Lock(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	os.WriteFile(lock, []byte("claude\n"), 0600)
	var errb bytes.Buffer
	code := maintenanceFailure("grant apply", container.ErrActiveExec, root, &errb)
	if code != 1 || !strings.Contains(errb.String(), "Active sessions:") || !strings.Contains(errb.String(), execID[:12]) || strings.Contains(errb.String(), execID) {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
}

func TestExistingInvalidGrantExecIsConfigError(t *testing.T) {
	root, id := unitEnv(t)
	d := newUnitDocker(t)
	withContainer(t, d, root, id)
	os.WriteFile(grants.FilePath(root, workspace.DefaultProfile), []byte("network = [\n"), 0600)
	var out, errb bytes.Buffer
	code := Run([]string{"exec", root, "--", "true"}, &out, &errb)
	if code != 95 || !strings.Contains(errb.String(), "agentbox grant check") || strings.Contains(errb.String(), "agentbox doctor") || strings.Contains(errb.String(), "creating container") {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
}

func TestManageReportsUnfinishedCreate(t *testing.T) {
	for _, status := range []string{envstate.StatusFailed, envstate.StatusInProgress} {
		t.Run(status, func(t *testing.T) {
			root, id := unitEnv(t)
			d := newUnitDocker(t)
			if err := envstate.Save(id, &envstate.File{Operation: &envstate.Operation{
				Kind: envstate.OpCreate, Status: status, Phase: envstate.PhaseCreating,
				Error: `ensure-user: username "alice" already exists`,
			}}); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(paths.EnvStateFile(id))
			if err != nil {
				t.Fatal(err)
			}
			var out, errb bytes.Buffer
			if code := Run([]string{"manage", root}, &out, &errb); code != 1 {
				t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
			}
			for _, want := range []string{root, id[:12], "unfinished create operation", "agentbox reset", "agentbox unmanage"} {
				if !strings.Contains(errb.String(), want) {
					t.Fatalf("missing %q: %s", want, errb.String())
				}
			}
			if out.Len() != 0 || strings.Contains(errb.String(), id) {
				t.Fatalf("misleading output or full ID: %s%s", out.String(), errb.String())
			}
			after, err := os.ReadFile(paths.EnvStateFile(id))
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("manage changed journal: %v", err)
			}
			for _, line := range strings.Split(d.log(), "\n") {
				for _, verb := range []string{"create ", "run ", "start ", "rm "} {
					if strings.HasPrefix(line, verb) {
						t.Fatalf("manage mutated Docker: %s", d.log())
					}
				}
			}
		})
	}
}

// A path whose registry entry was lost keeps its environment state; manage
// registers it again instead of pointing at reset, which needs a managed
// workspace. The session or "create now" resumes the journal afterwards.
func TestManageRegistersUnmanagedPathWithUnfinishedCreate(t *testing.T) {
	for _, tty := range []bool{false, true} {
		t.Run(fmt.Sprintf("tty=%v", tty), func(t *testing.T) {
			root, id := unitEnv(t)
			newUnitDocker(t)
			if err := envstate.Save(id, &envstate.File{Operation: &envstate.Operation{
				Kind: envstate.OpCreate, Status: envstate.StatusFailed, Phase: envstate.PhaseCreating,
			}}); err != nil {
				t.Fatal(err)
			}
			if _, err := workspace.Unmanage(root); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(paths.EnvStateFile(id))
			if err != nil {
				t.Fatal(err)
			}
			var started []string
			old := startWorkspace
			startWorkspace = func(root, profile, image string, w io.Writer) (*container.Info, bool, error) {
				started = append(started, root)
				return &container.Info{}, true, nil
			}
			t.Cleanup(func() { startWorkspace = old })
			var restore func()
			if tty {
				restore = prompt.SetAnswersForTest("y\n")
			} else {
				restore = prompt.SetNonInteractiveForTest()
			}
			var out, errb bytes.Buffer
			code := Run([]string{"manage", root}, &out, &errb)
			restore()
			if code != 0 || !strings.Contains(out.String(), "Managed "+root+" (id "+id[:12]+")") ||
				strings.Contains(errb.String(), "agentbox reset") || strings.Contains(errb.String(), "unfinished") {
				t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
			}
			roots, err := workspace.ManagedRoots()
			if err != nil || len(roots) != 1 || roots[0] != root {
				t.Fatalf("registry %v: %v", roots, err)
			}
			if (len(started) == 1) != tty {
				t.Fatalf("tty=%v started=%v", tty, started)
			}
			after, err := os.ReadFile(paths.EnvStateFile(id))
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("manage changed journal: %v", err)
			}
		})
	}
}

func TestManageCreateNowNamesOtherJournalCommand(t *testing.T) {
	root, id := unitEnv(t)
	newUnitDocker(t)
	st := &envstate.File{Operation: &envstate.Operation{Kind: envstate.OpUpgrade, Status: envstate.StatusFailed}}
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Unmanage(root); err != nil {
		t.Fatal(err)
	}
	old := startWorkspace
	startWorkspace = func(root, profile, image string, w io.Writer) (*container.Info, bool, error) {
		return nil, false, container.PendingOperation(st)
	}
	t.Cleanup(func() { startWorkspace = old })
	restore := prompt.SetAnswersForTest("y\n")
	var out, errb bytes.Buffer
	code := Run([]string{"manage", root}, &out, &errb)
	restore()
	if code != 1 || !strings.Contains(errb.String(), "Agentbox: "+root+" (id "+id[:12]+"): unfinished upgrade operation") ||
		!strings.Contains(errb.String(), "agentbox upgrade") || strings.Contains(errb.String(), "agentbox reset") ||
		strings.Contains(errb.String(), "unfinished maintenance") {
		t.Fatalf("exit %d: %s%s", code, out.String(), errb.String())
	}
}
