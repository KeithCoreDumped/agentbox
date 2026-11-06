package container

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// stubUVHost simulates a Linux host with uv on PATH, so grant parsing
// accepts uv = true and only the Docker mode decides.
func stubUVHost(t *testing.T, rootless bool) {
	t.Helper()
	t.Cleanup(grants.SetHostOSForTest("linux"))
	t.Cleanup(grants.SetHostUVForTest("/usr/bin/uv"))
	old := hostGOOS
	hostGOOS = "linux"
	t.Cleanup(func() { hostGOOS = old })
	stubContainerMode(t, rootless, nil)
}

// Rootful Docker with host uv: create must refuse uv = true before it prints
// progress, writes a create journal or runs docker create, and a fixed grant
// must then create directly (validation 261105-wsl-host-full finding 1).
func TestUVRootfulRejectedBeforeCreateJournal(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := canonicalTempDir(t)
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	stubUVHost(t, false)
	writeGrantFile(t, root, "uv = true\n")

	if _, err := grants.Load(root, "default"); err != nil {
		t.Fatalf("grant must parse with host uv present: %v", err)
	}

	a := Evaluate(root, "default", "img:tag")
	if !a.Blocked || !strings.Contains(a.Messages(), "uv = true requires Linux rootless Docker") || !strings.Contains(a.Messages(), "`agentbox grant check`") {
		t.Fatalf("not-created status must block the invalid grant and name grant check: %+v", a.Findings)
	}
	for _, f := range a.Findings {
		if strings.Contains(f.Message, "agentbox reset") || strings.Contains(f.Message, "agentbox upgrade") {
			t.Fatalf("finding points at maintenance that must fail: %q", f.Message)
		}
	}

	var progress bytes.Buffer
	_, created, err := Ensure(root, "default", "img:tag", &progress)
	var proxyErr *ProxyConfigError
	if err == nil || !errors.As(err, &proxyErr) || !strings.Contains(err.Error(), "uv = true requires Linux rootless Docker") || created {
		t.Fatalf("Ensure = created %v, %v; want ProxyConfigError", created, err)
	}
	if strings.Contains(progress.String(), "creating container") || strings.Contains(progress.String(), "applying grant") {
		t.Fatalf("progress printed before the platform check: %q", progress.String())
	}
	if st, err := envstate.Load(id); err != nil || (st != nil && (st.Operation != nil || st.BlocksSessions())) {
		t.Fatalf("create journal left behind: %+v, %v", st, err)
	}
	if calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls")); strings.Contains(string(calls), "\ncreate ") || strings.HasPrefix(string(calls), "create ") {
		t.Fatalf("docker create ran: %s", calls)
	}

	writeGrantFile(t, root, "")
	if _, created, err := Ensure(root, "default", "img:tag", io.Discard); err != nil || !created {
		t.Fatalf("Ensure after fixing the grant = created %v, %v", created, err)
	}
}

func TestCheckGrantRequirementsUV(t *testing.T) {
	stubUVHost(t, false)
	var proxyErr *ProxyConfigError
	if err := CheckGrantRequirements(grants.Grant{UV: true}); !errors.As(err, &proxyErr) {
		t.Fatalf("rootful uv = %v; want ProxyConfigError", err)
	}
	if err := CheckGrantRequirements(grants.Grant{}); err != nil {
		t.Fatal(err)
	}
	stubContainerMode(t, true, nil)
	if err := CheckGrantRequirements(grants.Grant{UV: true}); err != nil {
		t.Fatalf("rootless uv = %v", err)
	}
	stubContainerMode(t, false, errors.New("docker down"))
	if err := CheckGrantRequirements(grants.Grant{UV: true}); err == nil || errors.As(err, &proxyErr) {
		t.Fatalf("docker query failure = %v; want a plain error", err)
	}
	hostGOOS = "darwin"
	if err := CheckGrantRequirements(grants.Grant{UV: true}); !errors.As(err, &proxyErr) {
		t.Fatalf("non-Linux uv = %v; want ProxyConfigError", err)
	}
}
