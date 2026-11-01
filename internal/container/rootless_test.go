//go:build darwin || linux

package container

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
)

func stubContainerMode(t *testing.T, rootless bool, modeErr error) {
	t.Helper()
	oldUser, oldMode := containerUser, dockerRootless
	containerUser = func() (string, error) {
		if modeErr != nil {
			return "", modeErr
		}
		if rootless {
			return "0:0", nil
		}
		return "1001:1002", nil
	}
	dockerRootless = func() (bool, error) { return rootless, modeErr }
	t.Cleanup(func() { containerUser, dockerRootless = oldUser, oldMode })
}

func TestRootlessCreationAndHomeIdentity(t *testing.T) {
	log := filepath.Join(t.TempDir(), "calls")
	fakeDocker(t, fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> '%s'
`, log))
	stubContainerMode(t, true, nil)
	args, err := createArgs(createOpts{Name: "test", Root: "/ws", Home: "/home/alice", User: "alice", ImageTag: "img"})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--user 0:0") || strings.Contains(joined, "IS_SANDBOX") {
		t.Fatalf("creation args: %s", joined)
	}
	if err := ensureContainerUser("test", io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := initHomeRoot("img"); err != nil {
		t.Fatal(err)
	}
	got := string(mustRead(t, log))
	if !strings.Contains(got, "--ensure-user 0 0") || !strings.Contains(got, "--home-init /agentbox-homes 0 0") {
		t.Fatalf("helper calls: %s", got)
	}
	if _, err := createArgs(createOpts{Grant: grants.Grant{Network: "proxy"}}); err == nil {
		t.Fatal("rootless proxy accepted")
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDaemonFailureIsDiagnosticAndBlocksMaintenance(t *testing.T) {
	root, _, c := unifiedFixture(t)
	stubContainerMode(t, false, errors.New("probe unavailable"))
	for _, existing := range []*Info{nil, c} {
		assessment := EvaluateExisting(root, "default", "img:tag", existing, nil)
		found := false
		for _, f := range assessment.Findings {
			if strings.Contains(f.Message, "container user: unknown") {
				found = true
				if f.Blocked {
					t.Fatal("unknown user blocks whole diagnosis")
				}
			}
		}
		if !found {
			t.Fatal("missing unknown container user finding")
		}
	}
	if _, err := Upgrade(root, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil {
		t.Fatal("upgrade accepted unknown daemon")
	}
	if _, err := Reset(root, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil {
		t.Fatal("reset accepted unknown daemon")
	}
	if _, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil {
		t.Fatal("grant apply accepted unknown daemon")
	}
}

func TestRootlessProxyExpectedGrantDiagnostic(t *testing.T) {
	root, _, c := unifiedFixture(t)
	path := grants.FilePath(root, "default")
	os.MkdirAll(filepath.Dir(path), 0700)
	os.WriteFile(path, []byte(fmt.Sprintf("workspace = %q\nnetwork = %q\n", root, "proxy")), 0600)
	stubContainerMode(t, true, nil)
	for _, existing := range []*Info{nil, c} {
		a := EvaluateExisting(root, "default", "img:tag", existing, nil)
		found := false
		for _, f := range a.Findings {
			found = found || strings.Contains(f.Message, "rootless Docker does not support proxy")
		}
		if !found {
			t.Fatalf("missing unsupported expected proxy: %+v", a.Findings)
		}
		if !a.Blocked || !strings.Contains(a.Messages(), "invalid grant:") || !strings.Contains(a.Messages(), "agentbox grant check") {
			t.Fatalf("unsupported proxy must block and explain how to fix the grant: %+v", a.Findings)
		}
		for _, f := range a.Findings {
			if strings.Contains(f.Message, "agentbox upgrade") || strings.Contains(f.Message, "agentbox reset") {
				t.Fatalf("suggests maintenance that must fail: %q", f.Message)
			}
		}
		if a.Upgrade || a.Rebuild {
			t.Fatalf("unsupported proxy requested an upgrade notice: %+v", a)
		}
	}
	c.Labels[LabelNetwork] = "proxy"
	if got := strings.Join(ProxyNotes(*c), " "); !strings.Contains(got, "rootless Docker does not support proxy") {
		t.Fatalf("proxy notes: %s", got)
	}
}

func TestProxyDaemonProbeFailureRemainsDiagnostic(t *testing.T) {
	root, _, c := unifiedFixture(t)
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf("workspace = %q\nnetwork = %q\n", root, "proxy")), 0o600); err != nil {
		t.Fatal(err)
	}
	stubContainerMode(t, false, errors.New("probe unavailable"))
	a := EvaluateExisting(root, "default", "img:tag", c, nil)
	found := false
	for _, f := range a.Findings {
		if strings.Contains(f.Message, "probe unavailable") {
			found = true
			if f.Blocked {
				t.Fatalf("probe failure must remain diagnostic: %+v", a.Findings)
			}
		}
		if strings.Contains(f.Message, "invalid grant:") {
			t.Fatalf("probe failure does not prove the grant is invalid: %+v", a.Findings)
		}
	}
	if !found {
		t.Fatalf("missing daemon probe diagnostic: %+v", a.Findings)
	}
}

func TestRootfulDaemonPreflightDoesNotValidateCurrentGrant(t *testing.T) {
	root, _, _ := unifiedFixture(t)
	path := grants.FilePath(root, "default")
	os.MkdirAll(filepath.Dir(path), 0700)
	os.WriteFile(path, []byte("invalid TOML ["), 0600)
	stubContainerMode(t, false, nil)
	if err := checkWorkspaceDaemon(root, "default"); err != nil {
		t.Fatalf("rootful preflight changed behavior: %v", err)
	}
}
