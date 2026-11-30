//go:build darwin || linux

package container

import (
	"io"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Tool preparation (downloads on macOS) runs before the provisioning lock;
// the start under the lock only refreshes offline.
func TestStartPreparesToolsOutsideProvisioningLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	var prepared []bool // whether each preparation saw an existing container
	prepareStartTools = func(c *Info, image string) error {
		unlock, free, err := fslock.TryLock(paths.ProvisionLock(id))
		if err != nil || !free {
			t.Errorf("tools prepared while the provisioning lock is held (%v)", err)
		} else {
			unlock()
		}
		prepared = append(prepared, c != nil)
		return nil
	}
	var offline []bool
	refreshRunTools = func(_ Info, o bool, _ ...*hostinput.Reader) (map[string]tools.Entry, pkgcfg.Report, error) {
		offline = append(offline, o)
		return nil, pkgcfg.Report{}, nil
	}

	c, _, err := Ensure(root, "default", testPublishedImage, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := Stop(c.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Ensure(root, "default", testPublishedImage, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Ensure(root, "default", testPublishedImage, io.Discard); err != nil {
		t.Fatal(err)
	}
	// Create, then the stopped start; a running container needs neither.
	if len(prepared) != 2 || prepared[0] || !prepared[1] {
		t.Fatalf("preparations = %v", prepared)
	}
	if len(offline) == 0 {
		t.Fatal("start did not refresh the tool layer")
	}
	for _, o := range offline {
		if !o {
			t.Fatalf("start refreshed online under the provisioning lock: %v", offline)
		}
	}
	if _, _, err := RefreshRuntime(*c); err != nil || offline[len(offline)-1] {
		t.Fatalf("RefreshRuntime must refresh online: %v %v", offline, err)
	}
}

func TestStartReturnsInterruptedPreparation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	startEnsureDocker(t, workspace.ID(root, "default"), root)
	prepareStartTools = func(*Info, string) error { return tools.ErrInterrupted }
	if _, _, err := Ensure(root, "default", testPublishedImage, io.Discard); err != tools.ErrInterrupted {
		t.Fatalf("Ensure = %v", err)
	}
}
