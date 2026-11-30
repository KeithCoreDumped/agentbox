//go:build darwin || linux

package auxfiles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
)

// A rejected auxiliary file is skipped with a warning like an unreadable
// one: nothing is staged, and a previous delivery is neither replaced nor
// removed. Exiting 95 for required entries is the shim's job.
func TestSnapshotRejectsUntrustedHostInput(t *testing.T) {
	cases, outside, r := rejectedInputs(t, "s.json", `{"a":"`+outsideSecret+`"}`)
	const guest = ".config/x/s.json"
	runDir := t.TempDir()
	ok := filepath.Join(filepath.Dir(cases[0].path), "ok.json")
	if err := os.WriteFile(ok, []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if action, _, warn := Snapshot(ok, guest, openRW(t, runDir), "e0", r); action != ActionInstall || warn != "" {
		t.Fatalf("regular file inside the writable root: %v, %q", action, warn)
	}
	marker, _ := markerPaths(guest)
	for i, c := range cases {
		execID := "e" + string(rune('1'+i))
		action, observed, warn := Snapshot(c.path, guest, openRW(t, runDir), execID, r)
		if action != ActionNone || observed != "" || warn == "" {
			t.Errorf("%s: Snapshot = %v, %q, %q", c.name, action, observed, warn)
			continue
		}
		checkRejection(t, warn, c, outside)
		if _, err := os.Lstat(snapDir(runDir, execID)); !os.IsNotExist(err) {
			t.Errorf("%s: staged a snapshot: %v", c.name, err)
		}
		if b, err := os.ReadFile(filepath.Join(runDir, marker)); err != nil || string(b) != "e0" {
			t.Errorf("%s: delivery marker = %q, %v", c.name, b, err)
		}
	}
}

// rejectCase is a host input that the reader must refuse: a declared path
// whose resolution enters a container-writable root and then escapes it, or
// a FIFO inside that root.
type rejectCase struct {
	name, path, reason string
}

const outsideSecret = "OUTSIDE_SECRET_VALUE"

// rejectedInputs builds the cases for file name base; outside holds the
// escape target and must never appear in errors or warnings.
func rejectedInputs(t *testing.T, base, content string) (cases []rejectCase, outside string, r *hostinput.Reader) {
	t.Helper()
	dir := testutil.CanonicalTempDir(t)
	outside = testutil.CanonicalTempDir(t)
	target := filepath.Join(outside, "secret")
	if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(dir, "ws")
	home := filepath.Join(dir, "home")
	for _, d := range []string{ws, home} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rel, err := filepath.Rel(ws, target)
	if err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		filepath.Join(ws, "abs-"+base):   target,
		filepath.Join(ws, "rel-"+base):   rel,
		filepath.Join(ws, "hop-"+base):   target,
		filepath.Join(home, "dot-"+base): filepath.Join(ws, "hop-"+base),
	}
	for p, to := range links {
		if err := os.Symlink(to, p); err != nil {
			t.Fatal(err)
		}
	}
	fifo := filepath.Join(ws, "fifo-"+base)
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	const escape = "link escapes container-writable path"
	cases = []rejectCase{
		{"absolute escaping link", filepath.Join(ws, "abs-"+base), escape},
		{"relative escaping link", filepath.Join(ws, "rel-"+base), escape},
		{"dotfile into writable root then out", filepath.Join(home, "dot-"+base), escape},
		{"FIFO", fifo, "is not a regular file"},
	}
	return cases, outside, hostinput.New([]string{ws}, nil)
}

func checkRejection(t *testing.T, msg string, c rejectCase, outside string) {
	t.Helper()
	if !strings.Contains(msg, c.path) || !strings.Contains(msg, c.reason) {
		t.Errorf("%s: message lacks declared path or reason: %s", c.name, msg)
	}
	if strings.Contains(msg, outside) || strings.Contains(msg, outsideSecret) {
		t.Errorf("%s: message exposes the escape target: %s", c.name, msg)
	}
}
