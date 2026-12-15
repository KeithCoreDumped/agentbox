//go:build darwin || linux

package container

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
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
		{`{"HostConfig":{"DeviceRequests":[{"Driver":"cdi","Count":0,"DeviceIDs":["nvidia.com/gpu=all"],"Capabilities":null,"Options":null}]}}`, GPUCDI},
		{`{"HostConfig":{"DeviceRequests":[{"Driver":"cdi","DeviceIDs":["nvidia.com/gpu=0"]}]}}`, GPUMismatch},
		{`{"HostConfig":{"DeviceRequests":[{"Driver":"cdi","DeviceIDs":["nvidia.com/gpu=all","nvidia.com/gpu=0"]}]}}`, GPUMismatch},
		{`{"HostConfig":{"DeviceRequests":[{"Driver":"cdi","Count":-1,"DeviceIDs":["nvidia.com/gpu=all"]}]}}`, GPUMismatch},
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
	setGPUGrantValue(t, root, fmt.Sprint(enabled))
}

func setGPUGrantValue(t *testing.T, root, value string) {
	t.Helper()
	// gpu = true is Linux-only; parse it as Linux so the lifecycle runs on
	// every development host.
	t.Cleanup(grants.SetHostOSForTest("linux"))
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf("workspace = %q\ngpu = %s\n", root, value)), 0600); err != nil {
		t.Fatal(err)
	}
}

func gpuFixture(t *testing.T) (string, string, *Info) {
	t.Helper()
	// Linux-only grant parsing also needs Linux memory information when
	// this fixture runs on macOS, which has no /proc/meminfo.
	t.Cleanup(grants.SetMemInfoForTest("MemTotal: 16777216 kB\n"))
	root, id, c := unifiedFixture(t)
	setGPUGrant(t, root, true)
	c, err := applyGrant(root)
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
	if !a.GrantApply {
		t.Fatal("GPU change not evaluated")
	}
	var out bytes.Buffer
	res, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, &out)
	if err != nil {
		t.Fatal(err)
	}
	c := res.Container
	if c.ID == old.ID || c.GPUState() != GPUOff || c.HomeID() != old.HomeID() || !strings.Contains(out.String(), "gpu off") {
		t.Fatalf("new container %+v\n%s", c, out.String())
	}
	disabled := c
	onlyContainer(t, root, id)
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if !strings.Contains(string(calls), "commit ") {
		t.Fatal("no writable-layer snapshot")
	}
	if !strings.Contains(string(calls), "exec -u 0 "+disabled.ID+" sh -c "+gpuPlaceholderScript[:8]) {
		t.Fatal("snapshot generation kept GPU placeholders")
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
	o.RunDir = c.RunDir()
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
	lock, err := fslock.Lock(filepath.Join(paths.RunExecDir(c.RunRW()), "busy.lock"))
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
			releaseRegistration, err = fslock.Lock(filepath.Join(paths.RunExecDir(c.RunRW()), "registration.lock"))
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
	if err == nil || !strings.Contains(err.Error(), "runc create failed") || strings.Contains(err.Error(), "gpu = false") {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "json", c.ID)); err != nil {
		t.Fatal("existing container removed", err)
	}
}

// Docker start errors are returned as docker reports them; a non-GPU
// workspace container or the proxy never gets GPU guidance.
func TestStartFailureHasNoGPUHint(t *testing.T) {
	_, _, c := unifiedFixture(t)
	dir := filepath.Dir(dockerBin)
	if err := Stop(c.ID); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{c.ID, proxyName} {
		if err := os.WriteFile(filepath.Join(dir, "fail-start-"+target), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for name, err := range map[string]error{"workspace": Start(c.ID), "proxy": rawStart(proxyName)} {
		if err == nil || !strings.Contains(err.Error(), "runc create failed") || strings.Contains(err.Error(), "NVIDIA") || strings.Contains(err.Error(), "gpu = false") {
			t.Fatalf("%s err %v", name, err)
		}
	}
}

func TestGPUHostPreflight(t *testing.T) {
	stubContainerMode(t, false, nil)
	original, originalDXG := readGPUDriver, dxgDevice
	t.Cleanup(func() { readGPUDriver, dxgDevice = original, originalDXG })
	dxgDevice = filepath.Join(t.TempDir(), "dxg")
	readGPUDriver = func() (string, error) { return "NVRM version: 580", nil }
	if err := checkGPUHost(grants.Grant{GPU: true}); err != nil {
		t.Fatal(err)
	}
	missing := []func() (string, error){
		func() (string, error) { return "", os.ErrNotExist },
		func() (string, error) { return "", nil },
	}
	for _, m := range missing {
		readGPUDriver = m
		err := checkGPUHost(grants.Grant{GPU: true})
		if err == nil || !strings.Contains(err.Error(), "`gpu = false` and run `agentbox grant apply`") {
			t.Fatalf("err %v", err)
		}
	}
	// WSL2: no /proc/driver/nvidia, the Windows driver behind /dev/dxg.
	if err := os.WriteFile(dxgDevice, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, m := range missing {
		readGPUDriver = m
		if err := checkGPUHost(grants.Grant{GPU: true}); err != nil {
			t.Fatalf("WSL2 err %v", err)
		}
	}
	if err := os.Remove(dxgDevice); err != nil {
		t.Fatal(err)
	}
	if _, err := createArgs(createOpts{Name: "x", Root: "/ws", Home: "/home/test", ImageTag: "img", Grant: grants.Grant{GPU: true}}); err == nil || !strings.Contains(err.Error(), "NVIDIA driver") {
		t.Fatalf("create err %v", err)
	}
}

// A grant requesting GPUs on a host without the NVIDIA driver fails before
// the writable layer is saved, both on the first attempt and when the
// unfinished grant apply is resumed; the old container keeps running.
func TestGPUPreflightRunsBeforeCommit(t *testing.T) {
	t.Cleanup(grants.SetMemInfoForTest("MemTotal: 16777216 kB\n"))
	root, id, old := unifiedFixture(t)
	dir := filepath.Dir(dockerBin)
	setGPUGrant(t, root, true)
	readGPUDriver = func() (string, error) { return "", os.ErrNotExist }
	for _, attempt := range []string{"first", "resume"} {
		if err := os.WriteFile(filepath.Join(dir, "calls"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		_, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, &out)
		if err == nil || !strings.Contains(err.Error(), "gpu = false") {
			t.Fatalf("%s err %v", attempt, err)
		}
		if attempt == "resume" && !strings.Contains(out.String(), "resuming the unfinished grant apply") {
			t.Fatalf("not resumed: %s", out.String())
		}
		calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
		if strings.Contains(string(calls), "commit ") || strings.Contains(string(calls), "create ") || strings.Contains(out.String(), "saving container changes") {
			t.Fatalf("%s saved or created before the preflight:\n%s\n%s", attempt, calls, out.String())
		}
		current, err := Find(id)
		if err != nil || current.ID != old.ID || !current.Running() {
			t.Fatalf("old container not kept: %+v %v", current, err)
		}
	}
	readGPUDriver = func() (string, error) { return "fixture driver", nil }
	c, err := applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == old.ID || c.GPUState() != GPUAll {
		t.Fatalf("retry %+v", c)
	}
}

func TestGPUStartFailureRemovesCandidateAndRecovers(t *testing.T) {
	root, id, old := unifiedFixture(t)
	dir := filepath.Dir(dockerBin)
	setGPUGrant(t, root, true)
	if err := os.WriteFile(filepath.Join(dir, "fail-start-cid2"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := applyGrant(root); err == nil || !strings.Contains(err.Error(), "runc create failed") || strings.Contains(err.Error(), "NVIDIA") {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "json", "cid2")); !os.IsNotExist(err) {
		t.Fatal("candidate retained", err)
	}
	current, err := Find(id)
	if err != nil || current.ID != old.ID || !current.Running() {
		t.Fatalf("old container not kept: %+v %v", current, err)
	}
	if err := os.Remove(filepath.Join(dir, "fail-start-cid2")); err != nil {
		t.Fatal(err)
	}
	c, err := applyGrant(root)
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

func TestGPUDisableKeepsDataWhenStoppedContainerCannotStart(t *testing.T) {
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
	estimateReplacement = measureReplacement
	_, err := ApplyGrant(root, "default", testPublishedImage, Options{Yes: true}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "starting stopped container") {
		t.Fatalf("expected stopped GPU container error, got %v", err)
	}
	got := onlyContainer(t, root, id)
	if got.ID != old.ID || got.Running() {
		t.Fatalf("failed preflight changed container: %+v", got)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if strings.Contains(string(calls), "commit ") {
		t.Fatalf("failed preflight attempted a commit: %s", calls)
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

func TestGPUDisableThenRevisionMigration(t *testing.T) {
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
	if err := os.WriteFile(filepath.Join(dir, "calls"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	setGPUGrant(t, root, false)
	// The grant replacement transfers /tmp before migrating the revision.
	if _, err := ApplyGrant(root, "default", testPublishedImage, Options{Yes: true}, io.Discard); err != nil {
		t.Fatal(err)
	}
	c, err := Upgrade(root, "default", testPublishedImage, Options{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == old.ID || c.GPUState() != GPUOff {
		t.Fatalf("new container %+v", c)
	}
	st, _ = envstate.Load(id)
	if st.Revision != 2 || st.Operation != nil {
		t.Fatalf("state %+v", st)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if !strings.Contains(string(calls), "start "+old.ID) {
		t.Fatalf("old container was not started for /tmp transfer: %s", calls)
	}
}

func TestGPUPlaceholderScript(t *testing.T) {
	r := t.TempDir()
	lib := filepath.Join(r, "usr/lib/x86_64-linux-gnu")
	fw := filepath.Join(r, "usr/lib/firmware/nvidia/595.71.05")
	for _, d := range []string{filepath.Join(r, "usr/bin"), lib, fw} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, data string) {
		if err := os.WriteFile(filepath.Join(r, path), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, path string) {
		if err := os.Symlink(target, filepath.Join(r, path)); err != nil {
			t.Fatal(err)
		}
	}
	gone := []string{"usr/bin/nvidia-smi", "usr/lib/x86_64-linux-gnu/libcuda.so.595.71.05",
		"usr/lib/x86_64-linux-gnu/libnvidia-ml.so.595.71.05", "usr/lib/firmware/nvidia/595.71.05/gsp_ga10x.bin",
		"usr/lib/x86_64-linux-gnu/libcuda.so.1", "usr/lib/x86_64-linux-gnu/libcuda.so",
		"usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1"}
	for _, p := range gone[:4] {
		write(p, "")
	}
	link("libcuda.so.595.71.05", gone[4])
	link("libcuda.so.1", gone[5])
	link("libnvidia-ml.so.595.71.05", gone[6])
	// Real files, unrelated empty files and valid links are user data.
	kept := []string{"usr/bin/nvidia-real", "usr/lib/x86_64-linux-gnu/libcudart.so.12",
		"usr/lib/x86_64-linux-gnu/libcudart.so", "usr/lib/x86_64-linux-gnu/libempty.so", "usr/bin/empty-tool"}
	write(kept[0], "binary")
	write(kept[1], "library")
	link("libcudart.so.12", kept[2])
	write(kept[3], "")
	write(kept[4], "")
	out, err := exec.Command("sh", "-c", gpuPlaceholderScript, "sh", r).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if n := len(strings.Fields(string(out))); n != len(gone) {
		t.Fatalf("reported %d removals: %s", n, out)
	}
	for _, p := range gone {
		if _, err := os.Lstat(filepath.Join(r, p)); !os.IsNotExist(err) {
			t.Fatalf("%s not removed: %v", p, err)
		}
	}
	for _, p := range kept {
		if _, err := os.Lstat(filepath.Join(r, p)); err != nil {
			t.Fatalf("%s removed: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(r, "usr/lib/firmware/nvidia")); !os.IsNotExist(err) {
		t.Fatalf("empty firmware directory kept: %v", err)
	}
	if _, err := os.Stat(filepath.Join(r, "usr/lib/firmware")); err != nil {
		t.Fatalf("base firmware directory removed: %v", err)
	}
	out, err = exec.Command("sh", "-c", gpuPlaceholderScript, "sh", r).CombinedOutput()
	if err != nil || len(out) != 0 {
		t.Fatalf("second run %v: %s", err, out)
	}
}

func TestGPUPlaceholderCleanupOnlyForSnapshots(t *testing.T) {
	for _, tc := range []struct {
		name, snapshot, script, want string
		calls                        int
	}{
		{"fresh", "", "echo \"$@\" >> \"$(dirname \"$0\")/calls\"\n", "", 0},
		{"removed", "sha256:snap", "echo \"$@\" >> \"$(dirname \"$0\")/calls\"\nprintf '/usr/bin/nvidia-smi\\n/usr/lib/libcuda.so.1\\n'\n", "removed 2 empty NVIDIA placeholder files", 1},
		{"clean", "sha256:snap", "echo \"$@\" >> \"$(dirname \"$0\")/calls\"\n", "", 1},
		{"failure", "sha256:snap", "echo \"$@\" >> \"$(dirname \"$0\")/calls\"\necho boom >&2\nexit 1\n", "warning: could not remove NVIDIA placeholder files", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "docker")
			if err := os.WriteFile(p, []byte("#!/bin/sh\n"+tc.script), 0o700); err != nil {
				t.Fatal(err)
			}
			old := dockerBin
			dockerBin = p
			t.Cleanup(func() { dockerBin = old })
			var out bytes.Buffer
			cleanGPUPlaceholders(Info{ID: "cid"}, createOpts{SnapshotID: tc.snapshot}, &out)
			calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
			if n := strings.Count(string(calls), "exec -u 0 cid sh -c "); n != tc.calls {
				t.Fatalf("calls %d: %s", n, calls)
			}
			if tc.want == "" && out.Len() != 0 || !strings.Contains(out.String(), tc.want) {
				t.Fatalf("output %q", out.String())
			}
		})
	}
}
