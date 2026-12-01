//go:build darwin || linux

package pkgcfg

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
)

// A rejected uv or pip source is handled like any unreadable source:
// Refresh succeeds, reports the error, writes agentbox-only settings on the
// first run and keeps the previous generation afterwards (plan 261129 §2.5).
func TestRefreshRejectsUntrustedHostInput(t *testing.T) {
	const secret = "OUTSIDE_SECRET_VALUE"
	for _, kind := range []string{"absolute escaping link", "relative escaping link", "FIFO"} {
		t.Run(kind, func(t *testing.T) {
			dir := testutil.CanonicalTempDir(t)
			outside := testutil.CanonicalTempDir(t)
			run := t.TempDir()
			ws := filepath.Join(dir, "ws")
			home := filepath.Join(dir, "home")
			t.Setenv("XDG_CONFIG_HOME", ws)
			t.Setenv("XDG_CONFIG_DIRS", filepath.Join(dir, "xdg"))
			uv := filepath.Join(ws, "uv", "uv.toml")
			pip := filepath.Join(ws, "pip-custom.conf")
			t.Setenv("PIP_CONFIG_FILE", pip)
			targets := map[string]string{
				uv:  filepath.Join(outside, "uv.toml"),
				pip: filepath.Join(outside, "pip.conf"),
			}
			fixture(t, targets[uv], "index-url = 'https://"+secret+".example/simple'\n")
			fixture(t, targets[pip], "[global]\nindex-url = https://"+secret+".example/simple\n")
			if err := os.MkdirAll(filepath.Join(ws, "uv"), 0o700); err != nil {
				t.Fatal(err)
			}
			reason := "link escapes container-writable path"
			if kind == "FIFO" {
				reason = "is not a regular file"
			}
			reject := func() {
				t.Helper()
				for p, target := range targets {
					if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					var err error
					switch kind {
					case "absolute escaping link":
						err = os.Symlink(target, p)
					case "relative escaping link":
						var rel string
						if rel, err = filepath.Rel(filepath.Dir(p), target); err == nil {
							err = os.Symlink(rel, p)
						}
					default:
						err = unix.Mkfifo(p, 0o600)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			opts := Options{Home: home, GOOS: "linux", Input: hostinput.New([]string{ws}, nil)}
			check := func(r Report, want string) {
				t.Helper()
				if len(r.Errors) != 2 || len(r.Warnings) != 2 {
					t.Fatalf("%#v", r)
				}
				for i, p := range []string{uv, pip} {
					name := map[int]string{0: "uv.toml", 1: "pip.conf"}[i]
					for _, msg := range []string{r.Errors[i], r.Warnings[i]} {
						if !strings.Contains(msg, p) || !strings.Contains(msg, reason) {
							t.Errorf("message lacks declared path or reason: %s", msg)
						}
						if strings.Contains(msg, outside) || strings.Contains(msg, secret) {
							t.Errorf("message exposes the escape target: %s", msg)
						}
					}
					if !strings.Contains(r.Warnings[i], want+name) {
						t.Errorf("warning %q, want %q", r.Warnings[i], want+name)
					}
					if b, err := os.ReadFile(filepath.Join(run, "config", name)); err != nil || strings.Contains(string(b), secret) {
						t.Errorf("generated %s = %q, %v", name, b, err)
					}
				}
			}

			reject()
			r, err := Refresh(run, opts)
			if err != nil {
				t.Fatalf("rejected source must not block sessions: %v", err)
			}
			check(r, "no previously generated ")

			// Writing through the rejected entries would follow the link or
			// block on the FIFO.
			for p := range targets {
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
			}
			fixture(t, uv, "index-url = 'https://good.example/simple'\n")
			fixture(t, pip, "[global]\ntimeout = 3\n")
			if r, err = Refresh(run, opts); err != nil || len(r.Errors) != 0 {
				t.Fatalf("regular sources inside the writable root: %#v, %v", r, err)
			}
			reject()
			if r, err = Refresh(run, opts); err != nil {
				t.Fatal(err)
			}
			check(r, "keeping the previously generated ")
			if b, _ := os.ReadFile(filepath.Join(run, "config", "uv.toml")); !strings.Contains(string(b), "good.example") {
				t.Errorf("previous uv.toml replaced: %s", b)
			}
			if b, _ := os.ReadFile(filepath.Join(run, "config", "pip.conf")); !strings.Contains(string(b), "timeout = 3") {
				t.Errorf("previous pip.conf replaced: %s", b)
			}
			if r := Inspect(opts); len(r.Errors) != 2 {
				t.Errorf("doctor must see rejected sources: %#v", r)
			}
		})
	}
}
