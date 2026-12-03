//go:build darwin || linux

package container

import (
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// killRecordingDocker records `docker exec` invocations; inspect reports
// a running container.
const killRecordingDocker = `#!/bin/sh
dir="$(dirname "$0")"
case "$1" in
  inspect) printf '[{"Id":"cid","Name":"/c","State":{"Status":"running"},"Config":{"Labels":{"agentbox.home-volume":"` + homes.VolumeName + `"}}}]\n' ;;
  exec)    echo "$@" >> "$dir/execcalls" ;;
esac
exit 0
`

func TestKillExecArgs(t *testing.T) {
	dir := t.TempDir()
	fakeDocker(t, "#!/bin/sh\necho \"$@\" > \""+dir+"/args\"\n")
	if err := KillExec("cid123", "exec9"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "args"))
	if err != nil {
		t.Fatal(err)
	}
	want := "exec cid123 /usr/local/bin/agentbox-exec --kill exec9"
	if strings.TrimSpace(string(got)) != want {
		t.Fatalf("docker args = %q, want %q", got, want)
	}
}

// TestReapExecKillsOrphan: a released lock with a live pid file means the
// shim died mid-session — the reaper must --kill the group and clean up
// both files (docs/design/session-execution.md §4).
func TestReapExecKillsOrphan(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeDocker(t, killRecordingDocker)
	execDir := paths.RunExecDir(paths.RunDir("c"))
	if err := os.MkdirAll(execDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execDir, "id1.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execDir, "id1.pid"), []byte("4321"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execDir, "id1.files.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execDir, "id1.claude-settings.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshotDir := filepath.Join(filepath.Dir(execDir), "files", "snapshots", "id1")
	if err := os.MkdirAll(snapshotDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapshotDir, "config.json"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}

	reapExec("c", openRWTest(t, paths.RunDir("c")), "id1")

	calls, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "execcalls"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "exec c /usr/local/bin/agentbox-exec --kill id1") {
		t.Fatalf("no --kill call recorded:\n%s", calls)
	}
	for _, f := range []string{"id1.lock", "id1.pid", "id1.files.json", "id1.claude-settings.json"} {
		if _, err := os.Stat(filepath.Join(execDir, f)); !os.IsNotExist(err) {
			t.Errorf("%s still present after reap", f)
		}
	}
	if _, err := os.Stat(snapshotDir); !os.IsNotExist(err) {
		t.Errorf("orphan snapshot still present after reap: %v", err)
	}
}

// TestReapExecSkipsExitedSession: lock released and pid file already
// gone. The kill still goes through --kill — the in-container wrapper
// decides dead-vs-initializing, since a missing pid file can also mean
// the session was cancelled mid-spawn (docs/design/session-execution.md §4).
func TestReapExecSkipsExitedSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeDocker(t, killRecordingDocker)
	execDir := paths.RunExecDir(paths.RunDir("c"))
	if err := os.MkdirAll(execDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execDir, "id2.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	reapExec("c", openRWTest(t, paths.RunDir("c")), "id2")

	calls, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "execcalls"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "--kill id2") {
		t.Fatalf("reapExec skipped --kill for a released lock:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(execDir, "id2.lock")); !os.IsNotExist(err) {
		t.Fatal("id2.lock still present after reap")
	}
}

// TestReapExecBlocksUntilRelease: while the shim holds the lock, reapExec
// must not acquire it — the kill fires only after the shim dies.
func TestReapExecBlocksUntilRelease(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeDocker(t, killRecordingDocker)
	execDir := paths.RunExecDir(paths.RunDir("c"))
	if err := os.MkdirAll(execDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(execDir, "id3.lock")
	unlock, err := fslock.Lock(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execDir, "id3.pid"), []byte("55"), 0o600); err != nil {
		t.Fatal(err)
	}

	rw := openRWTest(t, paths.RunDir("c"))
	done := make(chan struct{})
	go func() {
		reapExec("c", rw, "id3")
		close(done)
	}()

	// The lock is held, so the kill cannot have fired yet.
	if _, err := os.Stat(filepath.Join(filepath.Dir(dockerBin), "execcalls")); !os.IsNotExist(err) {
		t.Fatal("reapExec killed while the shim lock was still held")
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	<-done
	calls, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "execcalls"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "--kill id3") {
		t.Fatalf("no --kill after lock release:\n%s", calls)
	}
}

// TestEnsureReaperProbesLock: ensureReaper spawns only when reaper.lock
// is free; a held lock means a live reaper (docs/design/session-execution.md §4).
func TestEnsureReaperProbesLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	spawned := fakeReaper(t)

	c := Info{ID: "cid", Name: "c"}
	// Lock free → spawn, keyed by container ID (replacement renames).
	if err := ensureReaper(c); err != nil {
		t.Fatal(err)
	}
	if len(*spawned) != 1 || (*spawned)[0] != "cid" {
		t.Fatalf("spawned = %v, want [cid]", *spawned)
	}

	// Lock held → no spawn.
	unlock, err := fslock.Lock(filepath.Join(c.RunDir(), reaperLockName))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := ensureReaper(c); err != nil {
		t.Fatal(err)
	}
	if len(*spawned) != 1 {
		t.Fatalf("spawned = %v, want no second spawn while reaper.lock held", *spawned)
	}
}

// TestRunReaperReapsAndExitsOnStop is the end-to-end loop: a stale
// lock+pid pair is reaped, and the reaper exits once the container
// reports stopped.
func TestRunReaperReapsAndExitsOnStop(t *testing.T) {
	stateDir, e := os.MkdirTemp("/tmp", "ab-reaper-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(stateDir)
	t.Setenv("XDG_STATE_HOME", stateDir)
	dir := t.TempDir()
	stub := `#!/bin/sh
dir="$(dirname "$0")"
case "$1" in
  inspect)
    state="$(cat "` + dir + `/state" 2>/dev/null || echo running)"
    printf '[{"Id":"cid","Name":"/c","State":{"Status":"%s"},"Config":{"Labels":{"agentbox.home-volume":"` + homes.VolumeName + `"}}}]\n' "$state" ;;
  exec)
    echo "$@" >> "` + dir + `/execcalls"
    echo exited > "` + dir + `/state" ;;
esac
exit 0
`
	path := filepath.Join(dir, "docker")
	if err := os.WriteFile(path, []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	old := dockerBin
	dockerBin = path
	t.Cleanup(func() { dockerBin = old })

	oldPoll := reaperPollInterval
	reaperPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { reaperPollInterval = oldPoll })

	execDir := paths.RunExecDir(paths.RunDir("c"))
	if err := os.MkdirAll(execDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execDir, "dead.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execDir, "dead.pid"), []byte("99"), 0o600); err != nil {
		t.Fatal(err)
	}

	if code := RunReaper("c"); code != 0 {
		t.Fatalf("RunReaper = %d", code)
	}
	calls, err := os.ReadFile(filepath.Join(dir, "execcalls"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "--kill dead") {
		t.Fatalf("reaper never killed the orphan:\n%s", calls)
	}
}

func TestCleanupResidualExecArgs(t *testing.T) {
	dir := t.TempDir()
	fakeDocker(t, "#!/bin/sh\necho \"$@\" > \""+dir+"/args\"\n")
	if err := CleanupResidualExec("cid123", "agy", []string{".gemini/antigravity-cli/antigravity-oauth-token"}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "args"))
	if err != nil {
		t.Fatal(err)
	}
	want := "exec cid123 /usr/local/bin/agentbox-exec --cleanup-residual agy .gemini/antigravity-cli/antigravity-oauth-token"
	if strings.TrimSpace(string(got)) != want {
		t.Fatalf("docker args = %q, want %q", got, want)
	}
}

func TestReapExecCallsCleanupResidual(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeDocker(t, killRecordingDocker)
	execDir := paths.RunExecDir(paths.RunDir("c"))
	if err := os.MkdirAll(execDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execDir, "id9.lock"), []byte("agy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(execDir, "id9.pid"), []byte("4321"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := `{"version":6,"cleanupCli":"agy","cleanupPaths":[".gemini/antigravity-cli/antigravity-oauth-token"]}`
	if err := os.WriteFile(filepath.Join(execDir, "id9.files.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	reapExec("c", openRWTest(t, paths.RunDir("c")), "id9")

	calls, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "execcalls"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(calls), "exec c /usr/local/bin/agentbox-exec --kill id9") {
		t.Fatalf("no --kill call recorded:\n%s", calls)
	}
	if !strings.Contains(string(calls), "exec c /usr/local/bin/agentbox-exec --cleanup-residual agy .gemini/antigravity-cli/antigravity-oauth-token") {
		t.Fatalf("no --cleanup-residual call recorded:\n%s", calls)
	}
	if _, err := os.Stat(filepath.Join(execDir, "id9.files.json")); !os.IsNotExist(err) {
		t.Fatal("id9.files.json still present after reap")
	}
}
