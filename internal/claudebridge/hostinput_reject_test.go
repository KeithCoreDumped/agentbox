//go:build darwin || linux

package claudebridge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
)

// A rejected settings file behaves like an unreadable one: Project fails
// and the managed session does not start (plan 261129 §2.5).
func TestProjectRejectsUntrustedHostInput(t *testing.T) {
	cases, outside, r := rejectedInputs(t, "settings.json", `{"model":"`+outsideSecret+`"}`)
	ok := filepath.Join(filepath.Dir(cases[0].path), "ok.json")
	if err := os.WriteFile(ok, []byte(`{"model":"inside"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if proj, _, err := Project(ok, []string{"model"}, r); err != nil || proj["model"] != "inside" {
		t.Fatalf("regular file inside the writable root: %v, %v", proj, err)
	}
	for _, c := range cases {
		proj, warnings, err := Project(c.path, []string{"model"}, r)
		if err == nil || proj != nil || len(warnings) != 0 {
			t.Errorf("%s: Project = %v, %v, %v", c.name, proj, warnings, err)
			continue
		}
		checkRejection(t, err.Error(), c, outside)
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
