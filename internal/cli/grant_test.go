package cli

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// fakeGrantApply replaces the container side of grant apply.
type fakeGrantApply struct {
	need    grantApplyNeed
	busy    bool
	applied int
	states  int
}

func installFakeGrantApply(t *testing.T, f *fakeGrantApply) {
	t.Helper()
	oldS, oldA, oldF, oldW := grantApplyState, applyGrant, findContainer, workspaceSessions
	t.Cleanup(func() { grantApplyState, applyGrant, findContainer, workspaceSessions = oldS, oldA, oldF, oldW })
	grantApplyState = func(string, string) (grantApplyStatus, error) {
		f.states++
		s := grantApplyStatus{need: f.need, busy: f.busy}
		if f.need == grantNeedsContainer {
			s.changes = []string{"mounts changed"}
		}
		if f.need == grantInPlace {
			s.changes = []string{"mac_address 02:00:00:00:00:01"}
		}
		return s, nil
	}
	workspaceSessions = func(string, string) []container.Session {
		if !f.busy {
			return nil
		}
		return []container.Session{{CLI: "claude", ExecID: "0123456789abcdef"}}
	}
	applyGrant = func(root, profile string, _ container.Options, _ io.Writer) (*container.ApplyResult, error) {
		f.applied++
		switch f.need {
		case grantNotCreated:
			return &container.ApplyResult{NotCreated: true}, nil
		case grantInEffect:
			return &container.ApplyResult{}, nil
		case grantInPlace:
			return &container.ApplyResult{Reconnected: true, Container: &container.Info{Name: "ws-" + workspace.ShortID(root, profile)}}, nil
		}
		return &container.ApplyResult{Replaced: true, Container: &container.Info{Name: "ws-" + workspace.ShortID(root, profile)}}, nil
	}
	findContainer = func(string, string) (*container.Info, error) { return nil, nil }
}

func TestGrantPath(t *testing.T) {
	verbEnv(t)
	root, path := managedWithGrant(t, "")
	var out, errb bytes.Buffer
	if code := cmdGrant([]string{"path", root}, &out, &errb); code != 0 || out.String() != path+"\n" {
		t.Fatalf("path = %d %q %q", code, out.String(), errb.String())
	}
	if code := cmdGrant([]string{"path", "--all"}, &out, &errb); code != 2 {
		t.Fatalf("path --all = %d", code)
	}
}

// grant check validates syntax, paths, and the [proxy] configuration that
// network = "proxy" needs, without Docker.
func TestGrantCheckReportsErrors(t *testing.T) {
	verbEnv(t)
	for _, tc := range []struct{ name, body, want string }{
		// Unlike /home (a symlink on macOS), / is canonical on both hosts.
		{"root mount", "[[mount]]\npath = \"/\"\n", "path is /"},
		{"proxy without config", "network = \"proxy\"\n", "network=proxy requires [proxy] configuration"},
		{"ssh dash host", "[[remote]]\nname = \"gpu\"\nhost = \"-oProxyCommand=x\"\ntarget = \"a1b2c3\"\n", "host must not start with '-'"},
		{"ssh duplicate", "[[remote]]\nname = \"gpu\"\nhost = \"h\"\ntarget = \"a1b2\"\n[[remote]]\nname = \"gpu\"\nhost = \"h\"\ntarget = \"a1b2\"\n", "listed more than once"},
		{"ssh unknown key", "[[remote]]\nname = \"gpu\"\nhost = \"h\"\ntarget = \"a1b2\"\nport = 22\n", "unknown grant key remote.port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, path := managedWithGrant(t, tc.body)
			t.Cleanup(func() { _, _ = workspace.Unmanage(root) })
			var out, errb bytes.Buffer
			code := cmdGrant([]string{"check", root}, &out, &errb)
			if code != 95 || !strings.Contains(errb.String(), "grant error: ") || !strings.Contains(errb.String(), path) || !strings.Contains(errb.String(), tc.want) || strings.Contains(out.String(), "grant valid") {
				t.Fatalf("check = %d stdout=%q stderr=%q", code, out.String(), errb.String())
			}
		})
	}
}

// With a valid [proxy] the platform check needs Docker; when Docker is
// unavailable it is a warning rather than an error.
func TestGrantCheckWarnsWhenProxyPlatformUnknown(t *testing.T) {
	verbEnv(t)
	writeConfig(t, hostProxy)
	root, _ := managedWithGrant(t, "network = \"proxy\"\n")
	var out, errb bytes.Buffer
	code := cmdGrant([]string{"check", root}, &out, &errb)
	if code != 0 || !strings.Contains(errb.String(), "cannot check platform support") || !strings.Contains(out.String(), "grant valid") {
		t.Fatalf("check = %d stdout=%q stderr=%q", code, out.String(), errb.String())
	}
}

func TestGrantCheckAll(t *testing.T) {
	verbEnv(t)
	good, _ := managedWithGrant(t, "")
	bad, _ := managedWithGrant(t, "[[mount]]\npath = \"/\"\n")
	var out, errb bytes.Buffer
	code := cmdGrant([]string{"check", "--all"}, &out, &errb)
	if code != 1 || !strings.Contains(out.String(), "Workspace: "+good) || !strings.Contains(out.String(), "Workspace: "+bad) || !strings.Contains(out.String(), "1 succeeded, 1 failed") {
		t.Fatalf("check --all = %d stdout=%q stderr=%q", code, out.String(), errb.String())
	}
	if code := cmdGrant([]string{"check", "--all", good}, &out, &errb); code != 2 {
		t.Fatalf("--all with PATH = %d", code)
	}
}

func TestGrantShowNotCreated(t *testing.T) {
	verbEnv(t)
	installFakeGrantApply(t, &fakeGrantApply{})
	root, _ := managedWithGrant(t, "shm_size = \"1g\"\n")
	var out, errb bytes.Buffer
	if code := cmdGrant([]string{"show", root}, &out, &errb); code != 0 {
		t.Fatalf("show = %d %q %q", code, out.String(), errb.String())
	}
	for _, want := range []string{"shm_size = \"1g\"", "Container: not created", "permission", "each session", "Host-derived", "user"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("show lacks %q:\n%s", want, out.String())
		}
	}
}

// grant show compares each item with the container.
func TestGrantShowApplied(t *testing.T) {
	verbEnv(t)
	f := &fakeGrantApply{}
	installFakeGrantApply(t, f)
	mount := t.TempDir()
	mount, _ = workspace.Canonicalize(mount)
	root, _ := managedWithGrant(t, "[[mount]]\npath = \""+mount+"\"\nmode = \"ro\"\n")
	none := []container.DeviceRequest{}
	findContainer = func(string, string) (*container.Info, error) {
		return &container.Info{Name: "ws", State: "running", Labels: map[string]string{}, DeviceRequests: &none}, nil
	}
	var out, errb bytes.Buffer
	if code := cmdGrant([]string{"show", root}, &out, &errb); code != 0 {
		t.Fatalf("show = %d %q %q", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "Container: ws (running)") || !lineHas(out.String(), "mount", "applied: no") || !lineHas(out.String(), "gpu", "applied: yes") {
		t.Fatalf("show:\n%s", out.String())
	}
}

func lineHas(s, key, want string) bool {
	for _, l := range strings.Split(s, "\n") {
		f := strings.Fields(l)
		if len(f) > 0 && f[0] == key && strings.Contains(l, want) {
			return true
		}
	}
	return false
}

func TestGrantEditNonInteractive(t *testing.T) {
	verbEnv(t)
	root, path := managedWithGrant(t, "")
	old := verbInteractive
	t.Cleanup(func() { verbInteractive = old })
	verbInteractive = func() bool { return false }
	var out, errb bytes.Buffer
	if code := cmdGrant([]string{"edit", root}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "agentbox grant path") {
		t.Fatalf("edit = %d %q", code, errb.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("non-interactive edit must not write the template: %v", err)
	}
}

func TestGrantEdit(t *testing.T) {
	addMount := func(dir string) func(string) {
		return appendText("\n[[mount]]\npath = \"" + dir + "\"\n")
	}
	t.Run("not created", func(t *testing.T) {
		verbEnv(t)
		f := &fakeGrantApply{need: grantNotCreated}
		installFakeGrantApply(t, f)
		root, path := managedWithGrant(t, "")
		dir, _ := workspace.Canonicalize(t.TempDir())
		fakeTerminal(t, "y\n", addMount(dir))
		var out, errb bytes.Buffer
		code := cmdGrant([]string{"edit", root}, &out, &errb)
		if code != 0 || !strings.Contains(out.String(), "will apply when the container is created") || strings.Contains(errb.String(), "Apply now?") || f.applied != 0 {
			t.Fatalf("edit = %d %q %q", code, out.String(), errb.String())
		}
		if b, _ := os.ReadFile(path); !strings.Contains(string(b), "workspace = ") {
			t.Fatalf("template was not written before editing: %q", b)
		}
	})
	for _, tc := range []struct {
		answer  string
		applied int
	}{{"y\n", 1}, {"n\n", 0}} {
		t.Run("created answer "+strings.TrimSpace(tc.answer), func(t *testing.T) {
			verbEnv(t)
			f := &fakeGrantApply{need: grantNeedsContainer}
			installFakeGrantApply(t, f)
			root, _ := managedWithGrant(t, "")
			dir, _ := workspace.Canonicalize(t.TempDir())
			fakeTerminal(t, tc.answer, addMount(dir))
			var out, errb bytes.Buffer
			code := cmdGrant([]string{"edit", root}, &out, &errb)
			if code != 0 || !strings.Contains(errb.String(), "Apply now? This creates a new container and keeps its writable layer. [y/N]") || f.applied != tc.applied {
				t.Fatalf("edit = %d applied %d %q %q", code, f.applied, out.String(), errb.String())
			}
		})
	}
	t.Run("active session defers apply", func(t *testing.T) {
		verbEnv(t)
		f := &fakeGrantApply{need: grantNeedsContainer, busy: true}
		installFakeGrantApply(t, f)
		root, _ := managedWithGrant(t, "")
		dir, _ := workspace.Canonicalize(t.TempDir())
		fakeTerminal(t, "y\n", addMount(dir))
		var out, errb bytes.Buffer
		code := cmdGrant([]string{"edit", root}, &out, &errb)
		for _, want := range []string{"needs replacing to apply the grant: mounts changed", "active session", "claude", "run `agentbox grant apply`"} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("missing %q: %q", want, out.String())
			}
		}
		if code != 0 || strings.Contains(errb.String(), "Apply now?") || strings.Contains(errb.String(), "cannot tell") || f.applied != 0 {
			t.Fatalf("edit = %d applied %d %q %q", code, f.applied, out.String(), errb.String())
		}
	})
	t.Run("mac_address applies in place", func(t *testing.T) {
		verbEnv(t)
		f := &fakeGrantApply{need: grantInPlace}
		installFakeGrantApply(t, f)
		root, _ := managedWithGrant(t, "")
		fakeTerminal(t, "y\n", func(path string) {
			b, _ := os.ReadFile(path)
			os.WriteFile(path, []byte(strings.Replace(string(b), "\n", "\nmac_address = \"02:00:00:00:00:01\"\n", 1)), 0o600)
		})
		var out, errb bytes.Buffer
		code := cmdGrant([]string{"edit", root}, &out, &errb)
		if code != 0 || !strings.Contains(errb.String(), "reconnects the container's network in place") || f.applied != 1 || !strings.Contains(out.String(), "grant applied in place") {
			t.Fatalf("edit = %d applied %d %q %q", code, f.applied, out.String(), errb.String())
		}
	})
	t.Run("mac_address with active session", func(t *testing.T) {
		verbEnv(t)
		f := &fakeGrantApply{need: grantInPlace, busy: true}
		installFakeGrantApply(t, f)
		root, _ := managedWithGrant(t, "")
		fakeTerminal(t, "y\n", func(path string) {
			b, _ := os.ReadFile(path)
			os.WriteFile(path, []byte(strings.Replace(string(b), "\n", "\nmac_address = \"02:00:00:00:00:01\"\n", 1)), 0o600)
		})
		var out, errb bytes.Buffer
		code := cmdGrant([]string{"edit", root}, &out, &errb)
		if code != 0 || !strings.Contains(out.String(), "network needs reconnecting to apply the grant: mac_address 02:00:00:00:00:01") || f.applied != 0 {
			t.Fatalf("edit = %d applied %d %q %q", code, f.applied, out.String(), errb.String())
		}
	})
	t.Run("invalid content is reported without apply prompt", func(t *testing.T) {
		verbEnv(t)
		f := &fakeGrantApply{need: grantNeedsContainer}
		installFakeGrantApply(t, f)
		root, _ := managedWithGrant(t, "")
		fakeTerminal(t, "y\n", appendText("\n[[mount]]\npath = \"/\"\n"))
		var out, errb bytes.Buffer
		code := cmdGrant([]string{"edit", root}, &out, &errb)
		if code != 95 || !strings.Contains(errb.String(), "grant error") || strings.Contains(errb.String(), "Apply now?") || f.applied != 0 || f.states != 0 {
			t.Fatalf("edit = %d %q %q", code, out.String(), errb.String())
		}
	})
}

func TestGrantApply(t *testing.T) {
	verbEnv(t)
	f := &fakeGrantApply{need: grantNotCreated}
	installFakeGrantApply(t, f)
	root, _ := managedWithGrant(t, "")
	var out, errb bytes.Buffer
	if code := cmdGrant([]string{"apply", root}, &out, &errb); code != 0 || !strings.Contains(out.String(), "will apply when the container is created") || f.applied != 1 {
		t.Fatalf("apply not created = %d %q %q", code, out.String(), errb.String())
	}
	f.need = grantInEffect
	out.Reset()
	if code := cmdGrant([]string{"apply", root}, &out, &errb); code != 0 || !strings.Contains(out.String(), "already in effect") || f.applied != 2 {
		t.Fatalf("apply in effect = %d %q", code, out.String())
	}
	f.need = grantNeedsContainer
	out.Reset()
	if code := cmdGrant([]string{"apply", root}, &out, &errb); code != 0 || !strings.Contains(out.String(), "grant applied") || f.applied != 3 {
		t.Fatalf("apply = %d %q", code, out.String())
	}
	f.need = grantInPlace
	out.Reset()
	if code := cmdGrant([]string{"apply", root}, &out, &errb); code != 0 || !strings.Contains(out.String(), "grant applied in place to ws-") || !strings.Contains(out.String(), "(network reconnected)") {
		t.Fatalf("apply in place = %d %q", code, out.String())
	}
	applyGrant = func(string, string, container.Options, io.Writer) (*container.ApplyResult, error) {
		return nil, &grants.FileError{Path: "/x.toml", Err: errors.New("bad")}
	}
	errb.Reset()
	if code := cmdGrant([]string{"apply", root}, &out, &errb); code != 95 || !strings.Contains(errb.String(), "hint: run `agentbox grant check`") {
		t.Fatalf("apply failure = %d %q", code, errb.String())
	}
}

// configFailure names the check command for the file at fault.
func TestConfigFailureHint(t *testing.T) {
	verbEnv(t)
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&grants.FileError{Path: "/w.toml", Err: errors.New("bad")}, "agentbox grant check"},
		{errors.New("/c/config.toml:1: unknown key image.tagg"), "agentbox config check"},
		{&container.ProxyConfigError{Err: errors.New("network=proxy requires [proxy] configuration")}, "agentbox grant check"},
		{&container.ProxyConfigError{Err: errors.New("mihomo rejected generated configuration")}, "agentbox config check"},
	} {
		var errb bytes.Buffer
		if code := configFailure(tc.err, "", &errb); code != 95 || !strings.Contains(errb.String(), "hint: run `"+tc.want+"`\n") {
			t.Errorf("%v: %d %q", tc.err, code, errb.String())
		}
	}
}
