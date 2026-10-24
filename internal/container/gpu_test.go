//go:build darwin || linux

package container

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/release"
)

func TestGPUInspect(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{`{}`, GPUUnknown}, {`{"HostConfig":null}`, GPUUnknown},
		{`{"HostConfig":{}}`, GPUOff}, {`{"HostConfig":{"DeviceRequests":null}}`, GPUOff},
		{`{"HostConfig":{"DeviceRequests":[]}}`, GPUOff},
		{`{"HostConfig":{"DeviceRequests":[{"Count":-1,"Capabilities":[["other"],["compute","gpu"]]}]}}`, GPUAll},
		{`{"HostConfig":{"DeviceRequests":[{"Driver":"nvidia","Count":-1,"Capabilities":[["gpu"]],"Options":{}}]}}`, GPUAll},
		{`{"HostConfig":{"DeviceRequests":[{"Count":1,"Capabilities":[["gpu"]]}]}}`, GPUMismatch},
		{`{"HostConfig":{"DeviceRequests":[{"Count":-1,"DeviceIDs":["0"],"Capabilities":[["gpu"]]}]}}`, GPUMismatch},
		{`{"HostConfig":{"DeviceRequests":[{"Driver":"other","Count":-1,"Capabilities":[["gpu"]]}]}}`, GPUMismatch},
		{`{"HostConfig":{"DeviceRequests":[{"Count":-1,"Capabilities":[["gpu"]],"Options":{"x":"y"}}]}}`, GPUMismatch},
		{`{"HostConfig":{"DeviceRequests":[{"Count":-1,"Capabilities":[["gpu"]]},{"Count":-1,"Capabilities":[["gpu"]]}]}}`, GPUMismatch},
		{`{"HostConfig":{"DeviceRequests":[{"Count":-1,"Capabilities":[["compute"]]}]}}`, GPUMismatch},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			cs, e := decodeContainerInspect([]byte("[" + tc.raw + "]"))
			if e != nil {
				t.Fatal(e)
			}
			if got := cs[0].GPUState(); got != tc.want {
				t.Fatalf("%s != %s", got, tc.want)
			}
		})
	}
}

func setGPUGrant(t *testing.T, root string, enabled bool) {
	t.Helper()
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf("workspace = %q\ngpu = %t\n", root, enabled)), 0600); err != nil {
		t.Fatal(err)
	}
}

func gpuFixture(t *testing.T) (string, string, *Info) {
	t.Helper()
	root, id, c := unifiedFixture(t)
	setGPUGrant(t, root, true)
	c, err := Recreate(root, "default", "img:tag", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return root, id, c
}

func TestGPUGrantLifecycle(t *testing.T) {
	root, id, old := gpuFixture(t)
	if old.GPUState() != GPUAll {
		t.Fatalf("GPU request %s", old.GPUState())
	}
	setGPUGrant(t, root, false)
	a := Evaluate(root, "default", "img:tag")
	if !a.Recreate {
		t.Fatal("GPU change not evaluated")
	}
	c, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == old.ID || c.GPUState() != GPUOff || c.HomeID() != old.HomeID() {
		t.Fatalf("new generation %+v", c)
	}
	st, _ := envstate.Load(id)
	if st.ActiveGeneration != 3 || len(st.Generations) != 3 {
		t.Fatalf("state %+v", st)
	}
	var out bytes.Buffer
	c, err = Rollback(root, "default", old.Generation(), &out)
	if err != nil {
		t.Fatal(err)
	}
	if c.GPUState() != GPUAll || !strings.Contains(out.String(), "still has all GPUs") {
		t.Fatalf("rollback %s %+v", out.String(), c)
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if !strings.Contains(string(calls), "commit ") {
		t.Fatal("no writable-layer snapshot")
	}
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "run ") && strings.Contains(line, "--gpus") {
			t.Fatalf("auxiliary container got GPU: %s", line)
		}
	}
}

func TestGPUCandidateRejectsActualDrift(t *testing.T) {
	root, id, c := gpuFixture(t)
	g, _ := grants.Load(root, "default")
	o, err := newCreateOpts(root, "default", id, "img:tag", c.Labels[LabelImageDigest], c.Name, c.Generation(), c.Version(), "snapshot", c.SnapshotImage(), g)
	if err != nil {
		t.Fatal(err)
	}
	// Use the actual labels and mount identity; only authorization differs.
	o.BaseImage = c.Labels[LabelImage]
	o.BaseDigest = c.Labels[LabelImageDigest]
	o.RunDir = paths.RunDir(c.Name)
	empty := []DeviceRequest{}
	c.DeviceRequests = &empty
	if err := validateCandidate(*c, o); err == nil || !strings.Contains(err.Error(), "GPU request") {
		t.Fatalf("err %v", err)
	}
}

func TestGPUDriverRecordAndRecovery(t *testing.T) {
	root, _, c := gpuFixture(t)
	original := readGPUDriver
	t.Cleanup(func() { readGPUDriver = original })
	version := "driver 1"
	readGPUDriver = func() (string, error) { return version, nil }
	recordGPUDriver(*c)
	if GPUDriverState(*c) != "current" {
		t.Fatal(GPUDriverState(*c))
	}
	if err := recoverGPUDriver(c, io.Discard); err != nil {
		t.Fatal(err)
	}
	version = "driver 2"
	lock, err := fslock.Lock(filepath.Join(paths.RunExecDir(c.Name), "busy.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := recoverGPUDriver(c, io.Discard); err == nil || !strings.Contains(err.Error(), "active sessions") {
		t.Fatalf("busy err %v", err)
	}
	_ = lock()
	if err := recoverGPUDriver(c, io.Discard); err != nil {
		t.Fatal(err)
	}
	if GPUDriverState(*c) != "current" {
		t.Fatal(GPUDriverState(*c))
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if !strings.Contains(string(calls), "stop "+c.ID) || !strings.Contains(string(calls), "start "+c.ID) {
		t.Fatal(string(calls))
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	readGPUDriver = func() (string, error) { return "", os.ErrNotExist }
	recordGPUDriver(*c)
	if _, err := os.Stat(driverPath(*c)); !os.IsNotExist(err) {
		t.Fatalf("old record retained: %v", err)
	}
	if GPUDriverState(*c) != GPUUnknown {
		t.Fatal(GPUDriverState(*c))
	}
}

func TestGPUDriverRegistrationSerialized(t *testing.T) {
	root, _, c := gpuFixture(t)
	original := readGPUDriver
	t.Cleanup(func() { readGPUDriver = original })
	version := "old"
	readGPUDriver = func() (string, error) { return version, nil }
	recordGPUDriver(*c)
	var releaseRegistration func() error
	registered := make(chan struct{})
	allow := make(chan struct{})
	first := make(chan error, 1)
	go func() {
		_, _, err := EnsureHeldRegister(root, "default", "img:tag", io.Discard, func(c *Info) error {
			close(registered)
			<-allow
			var err error
			releaseRegistration, err = fslock.Lock(filepath.Join(paths.RunExecDir(c.Name), "registration.lock"))
			return err
		})
		first <- err
	}()
	<-registered
	// Simulate the host update in the gap that used to exist between ensure
	// and LockExec. The other ensure must wait for registration to finish.
	version = "new"
	second := make(chan error, 1)
	go func() { _, _, err := EnsureHeld(root, "default", "img:tag", io.Discard); second <- err }()
	select {
	case err := <-second:
		t.Fatalf("recovery bypassed registration: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(allow)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	defer func() {
		if releaseRegistration != nil {
			_ = releaseRegistration()
		}
	}()
	if err := <-second; err == nil || !strings.Contains(err.Error(), "active sessions") {
		t.Fatalf("err %v", err)
	}
}

func TestGPUStartFailurePreservesExisting(t *testing.T) {
	_, _, c := gpuFixture(t)
	dir := filepath.Dir(dockerBin)
	if err := Stop(c.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fail-start-"+c.ID), nil, 0600); err != nil {
		t.Fatal(err)
	}
	err := Start(c.ID)
	if err == nil || !strings.Contains(err.Error(), "NVIDIA hook unavailable") || !strings.Contains(err.Error(), "gpu = false") {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "json", c.ID)); err != nil {
		t.Fatal("existing container removed", err)
	}
}

func TestGPUStartFailureRemovesCandidateAndRecovers(t *testing.T) {
	root, id, old := unifiedFixture(t)
	dir := filepath.Dir(dockerBin)
	setGPUGrant(t, root, true)
	if err := os.WriteFile(filepath.Join(dir, "fail-start-cid2"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard); err == nil || !strings.Contains(err.Error(), "NVIDIA Container Toolkit") {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "json", "cid2")); !os.IsNotExist(err) {
		t.Fatal("candidate retained", err)
	}
	current, err := Find(id)
	if err != nil || current.ID != old.ID || !current.Running() {
		t.Fatalf("old generation not restored: %+v %v", current, err)
	}
	if err := os.Remove(filepath.Join(dir, "fail-start-cid2")); err != nil {
		t.Fatal(err)
	}
	c, err := Upgrade(root, "default", "img:tag", UpgradeOptions{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == "cid2" || c.GPUState() != GPUAll {
		t.Fatalf("retry %+v", c)
	}
}

func TestGPUUnknownDoesNotBlockMaintenance(t *testing.T) {
	root, id, c := unifiedFixture(t)
	c.DeviceRequests = nil
	st, _ := envstate.Load(id)
	a := EvaluateExisting(root, "default", "img:tag", c, st)
	if a.Blocked {
		t.Fatal(a.Messages())
	}
}

func TestGPUExposureWarnings(t *testing.T) {
	for _, tc := range []struct {
		runtime, env string
		want         int
	}{{"runc", "[]", 0}, {"nvidia", "[]", 1}, {"runc", `["NVIDIA_VISIBLE_DEVICES=all"]`, 1}, {"nvidia", `["NVIDIA_VISIBLE_DEVICES=none"]`, 2}} {
		t.Run(tc.runtime+tc.env, func(t *testing.T) {
			dir := t.TempDir()
			script := "#!/bin/sh\ncase \"$1\" in\ninfo) echo '" + tc.runtime + "';;\nimage) echo '" + tc.env + "';;\nesac\n"
			p := filepath.Join(dir, "docker")
			if err := os.WriteFile(p, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			old := dockerBin
			dockerBin = p
			t.Cleanup(func() { dockerBin = old })
			if notes := GPUExposureWarnings("img"); len(notes) != tc.want {
				t.Fatal(notes)
			}
		})
	}
}

func TestGPUDriverRestartFailureNoLoop(t *testing.T) {
	_, _, c := gpuFixture(t)
	original := readGPUDriver
	t.Cleanup(func() { readGPUDriver = original })
	readGPUDriver = func() (string, error) { return "new", nil }
	if err := os.WriteFile(driverPath(*c), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(dockerBin)
	if err := os.WriteFile(filepath.Join(dir, "fail-start-"+c.ID), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := recoverGPUDriver(c, io.Discard); err == nil {
		t.Fatal("restart succeeded")
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if n := strings.Count(string(calls), "start "+c.ID); n != 2 {
		t.Fatalf("start attempts including creation %d", n)
	}
}

func TestGPUInspectJSONShape(t *testing.T) {
	var d DeviceRequest
	if err := json.Unmarshal([]byte(`{"Driver":"nvidia","Count":-1,"Capabilities":[["gpu"]]}`), &d); err != nil {
		t.Fatal(err)
	}
}

func TestGPUDisableRecoversWithoutStartingBrokenOldGeneration(t *testing.T) {
	root, id, old := gpuFixture(t)
	setImageVersion(t, 1)
	st, _ := envstate.Load(id)
	st.SetApplied(1, 1)
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	if err := cacheRelease(testPublishedImage, &release.Manifest{SchemaVersion: 1, CompatEpoch: 1, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(dockerBin)
	if err := Stop(old.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fail-start-"+old.ID), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "calls"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	setGPUGrant(t, root, false)
	c, err := Upgrade(root, "default", testPublishedImage, UpgradeOptions{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == old.ID || c.GPUState() != GPUOff {
		t.Fatalf("new generation %+v", c)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if strings.Contains(string(calls), "start "+old.ID) {
		t.Fatalf("started broken GPU generation: %s", calls)
	}
	if !strings.Contains(string(calls), "commit --change LABEL io.agentbox.snapshot=true "+old.ID) {
		t.Fatal("writable layer not committed", string(calls))
	}
}

func TestGPUDriverMissingRecordDoesNotRestart(t *testing.T) {
	_, _, c := gpuFixture(t)
	old := readGPUDriver
	t.Cleanup(func() { readGPUDriver = old })
	readGPUDriver = func() (string, error) { return "new", nil }
	_ = os.Remove(driverPath(*c))
	if err := os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "calls"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := recoverGPUDriver(c, io.Discard); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if len(calls) != 0 {
		t.Fatal(string(calls))
	}
}

func TestGPUDisableBeforeRevisionMigration(t *testing.T) {
	root, id, old := gpuFixture(t)
	setImageVersion(t, 2)
	st, _ := envstate.Load(id)
	st.SetApplied(1, 1)
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	if err := cacheRelease(testPublishedImage, &release.Manifest{SchemaVersion: 1, CompatEpoch: 1, Revision: 2, Migrations: []release.Migration{{From: 1, To: 2, ID: "rev2", Steps: []release.Step{{ID: "step", Kind: "command", Apply: []string{"true"}}}}}}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(dockerBin)
	if err := Stop(old.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fail-start-"+old.ID), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "calls"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	setGPUGrant(t, root, false)
	c, err := Upgrade(root, "default", testPublishedImage, UpgradeOptions{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == old.ID || c.GPUState() != GPUOff {
		t.Fatalf("new generation %+v", c)
	}
	st, _ = envstate.Load(id)
	if st.Revision != 2 || st.Operation != nil {
		t.Fatalf("state %+v", st)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if strings.Contains(string(calls), "start "+old.ID) {
		t.Fatal(string(calls))
	}
}
