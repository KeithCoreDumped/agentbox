//go:build darwin || linux

package container

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

func TestCreateArgsQuoteCommaPaths(t *testing.T) {
	g := grants.Grant{Mounts: []grants.Mount{{Path: "/opt/x,y", Mode: grants.MountModeRO}}}
	args := mustCreateArgs(t, createOpts{
		Name: "n", Root: "/ws/a,b", Profile: "default", ID: "id", ImageTag: "img", Digest: "dig",
		RunDir: "/run", User: "alice", Home: "/home/alice", Grant: g, Generation: 1,
	})
	var mounts []string
	for i, a := range args {
		if a == "-v" {
			t.Fatalf("bind mount passed with -v: %s", args[i+1])
		}
		if a == "--mount" {
			mounts = append(mounts, args[i+1])
		}
	}
	for _, want := range []string{
		`type=bind,"src=/ws/a,b","dst=/ws/a,b"`,
		`type=bind,"src=/opt/x,y","dst=/opt/x,y",readonly`,
		"type=bind,src=/run,dst=" + paths.GuestRunDir,
	} {
		found := false
		for _, m := range mounts {
			found = found || m == want
		}
		if !found {
			t.Errorf("missing --mount %s in %q", want, mounts)
		}
	}
}

// Containers created before --mount carry -v binds; both forms must read
// the same so evaluate does not mark them stale.
func TestHostMountsMergesMountsAndBinds(t *testing.T) {
	got := hostMounts(
		[]inspectMount{{Type: "bind", Source: "/opt/x", Target: "/opt/x", ReadOnly: true}},
		[]string{"/ws:/ws", "/grant:/grant:ro"},
	)
	want := []homes.Mount{
		{Type: "bind", Source: "/opt/x", Target: "/opt/x", ReadOnly: true},
		{Type: "bind", Source: "/ws", Target: "/ws"},
		{Type: "bind", Source: "/grant", Target: "/grant", ReadOnly: true},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("hostMounts = %+v", got)
	}
}

func TestStartRefusesMissingBindSource(t *testing.T) {
	fakeDocker(t, "#!/bin/sh\necho \"$@\" >> \"$(dirname \"$0\")/calls\"\n")
	statBindSource = os.Stat
	missing := filepath.Join(t.TempDir(), "gone")
	c := Info{ID: "cid1", Name: "n", State: "exited", HostMounts: []homes.Mount{
		{Type: "bind", Source: t.TempDir(), Target: "/ws"},
		{Type: "bind", Source: missing, Target: missing, ReadOnly: true},
	}}
	err := startContainer(c, nil)
	if err == nil || !strings.Contains(err.Error(), "restore "+missing) || !strings.Contains(err.Error(), "rollback/upgrade") {
		t.Fatalf("start error = %v", err)
	}
	if calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls")); len(calls) != 0 {
		t.Fatalf("docker called: %s", calls)
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Fatalf("missing source was created: %v", err)
	}
}

func TestRollbackMissingBindSourceKeepsCurrentRunning(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	mount := grantMountFixture(t)
	writeGrant := func(extra string) {
		path := grants.FilePath(root, "default")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(fmt.Sprintf("workspace = %q\n%s", root, extra)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeGrant(fmt.Sprintf("\n[[mount]]\npath = %q\n", mount))
	withMount, err := Recreate(root, "default", "img:tag", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	writeGrant("")
	current, err := Recreate(root, "default", "img:tag", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(mount); err != nil {
		t.Fatal(err)
	}
	statBindSource = os.Stat
	callsPath := filepath.Join(filepath.Dir(dockerBin), "calls")
	if err := os.WriteFile(callsPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Rollback(root, "default", withMount.Generation(), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "restore "+mount) {
		t.Fatalf("rollback error = %v", err)
	}
	calls, _ := os.ReadFile(callsPath)
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "stop ") || strings.HasPrefix(line, "start ") {
			t.Fatalf("rollback changed container state: %s", calls)
		}
	}
	st, err := envstate.Load(id)
	if err != nil || st.ActiveGeneration != current.Generation() || st.Operation != nil {
		t.Fatalf("state %+v, %v", st, err)
	}
	if c, err := Find(id); err != nil || c == nil || c.ID != current.ID || !c.Running() {
		t.Fatalf("current generation %+v, %v", c, err)
	}
	if _, err := os.Lstat(mount); !os.IsNotExist(err) {
		t.Fatalf("missing source was created: %v", err)
	}
}

// A stopped active generation whose bind source is gone is blocked in
// status with start's message; a running one keeps its live mounts.
func TestEvaluateReportsMissingBindSourceWhenStopped(t *testing.T) {
	root, id, _ := unifiedFixture(t)
	mount := grantMountFixture(t)
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf("workspace = %q\n\n[[mount]]\npath = %q\n", root, mount)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Recreate(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	// Drop the mount from the grant so only the recorded bind is missing.
	if err := os.WriteFile(path, []byte(fmt.Sprintf("workspace = %q\n", root)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(mount); err != nil {
		t.Fatal(err)
	}
	statBindSource = os.Stat
	if a := Evaluate(root, "default", "img:tag"); strings.Contains(a.Messages(), "bind mount source") {
		t.Fatalf("running container blocked: %+v", a.Findings)
	}
	c, err := Find(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := Stop(c.ID); err != nil {
		t.Fatal(err)
	}
	c, _ = Find(id)
	if c.Running() {
		t.Fatal("fixture did not stop")
	}
	want := checkBindSources(*c)
	if want == nil {
		t.Fatal("checkBindSources found no missing source")
	}
	a := Evaluate(root, "default", "img:tag")
	if !a.Blocked || !strings.Contains(a.Messages(), want.Error()) || !strings.Contains(a.Messages(), "restore "+mount) {
		t.Fatalf("findings = %+v", a.Findings)
	}
	if _, err := os.Lstat(mount); !os.IsNotExist(err) {
		t.Fatalf("missing source was created: %v", err)
	}
}
