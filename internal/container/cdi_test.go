//go:build darwin || linux

package container

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
)

// stubCDI fakes the daemon's CDI view and the host driver version.
func stubCDI(t *testing.T, dirs []string, ids []string, known bool, driver string) {
	t.Helper()
	oldDirs, oldDisc, oldDriver := cdiSpecDirs, cdiDiscovered, readGPUDriver
	t.Cleanup(func() { cdiSpecDirs, cdiDiscovered, readGPUDriver = oldDirs, oldDisc, oldDriver })
	cdiSpecDirs = func() ([]string, error) { return dirs, nil }
	cdiDiscovered = func() ([]string, bool) { return ids, known }
	readGPUDriver = func() (string, error) {
		if driver == "" {
			return "", os.ErrNotExist
		}
		return "NVRM version: NVIDIA UNIX Open Kernel Module for x86_64  " + driver + "  Release Build", nil
	}
}

func writeSpec(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckCDISpec(t *testing.T) {
	dir := t.TempDir()
	spec := "cdiVersion: 0.5.0\nkind: nvidia.com/gpu\ncontainerEdits:\n  mounts:\n  - hostPath: /usr/lib/x86_64-linux-gnu/libcuda.so.570.86.15\n"
	writeSpec(t, dir, "nvidia.yaml", spec)
	writeSpec(t, dir, "other.yaml", "kind: vendor.com/x\n570.1.1\n")
	writeSpec(t, dir, "ignored.txt", "kind: nvidia.com/gpu\n")
	all := []string{cdiDevice, "nvidia.com/gpu=0"}

	stubCDI(t, nil, nil, true, "570.86.15")
	if err := checkCDISpec(); err == nil || !strings.Contains(err.Error(), "CDI disabled") {
		t.Fatalf("disabled: %v", err)
	}

	stubCDI(t, []string{dir}, all, true, "570.86.15")
	if err := checkCDISpec(); err != nil {
		t.Fatalf("current: %v", err)
	}
	// Without discovered devices (Docker < 28) the spec files decide.
	stubCDI(t, []string{dir}, nil, false, "570.86.15")
	if err := checkCDISpec(); err != nil {
		t.Fatalf("older daemon: %v", err)
	}
	// WSL2 has no /proc/driver/nvidia: the version check is skipped.
	stubCDI(t, []string{dir}, all, true, "")
	if err := checkCDISpec(); err != nil {
		t.Fatalf("no driver version: %v", err)
	}

	stubCDI(t, []string{dir}, all, true, "580.65.06")
	if err := checkCDISpec(); err == nil || !strings.Contains(err.Error(), "does not match host driver 580.65.06") || !strings.Contains(err.Error(), "nvidia-ctk cdi generate") {
		t.Fatalf("stale: %v", err)
	}

	empty := t.TempDir()
	for _, tc := range []struct {
		ids   []string
		known bool
	}{{[]string{"nvidia.com/gpu=0"}, true}, {nil, false}} {
		stubCDI(t, []string{empty}, tc.ids, tc.known, "570.86.15")
		err := checkCDISpec()
		if err == nil || !strings.Contains(err.Error(), "no CDI device "+cdiDevice) || !strings.Contains(err.Error(), "--output "+empty+"/nvidia.yaml") || !strings.Contains(err.Error(), cdiDocURL) {
			t.Fatalf("missing %v: %v", tc, err)
		}
	}
	// The daemon is authoritative when it reports devices: a readable spec
	// it failed to load does not pass.
	stubCDI(t, []string{dir}, nil, true, "570.86.15")
	if err := checkCDISpec(); err == nil || !strings.Contains(err.Error(), "no CDI device") {
		t.Fatalf("not discovered: %v", err)
	}

	old := cdiSpecDirs
	cdiSpecDirs = func() ([]string, error) { return nil, errors.New("boom") }
	defer func() { cdiSpecDirs = old }()
	if err := checkCDISpec(); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("info error: %v", err)
	}
}

func TestCDIOutputDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	user := filepath.Join(home, ".config", "cdi")
	for _, tc := range []struct {
		dirs []string
		want string
	}{
		{[]string{"/etc/cdi", "/var/run/cdi", user, "/run/user/1000/cdi"}, user},
		{[]string{"/etc/cdi", "/run/user/1000/cdi"}, "/run/user/1000/cdi"},
		{[]string{"/var/run/cdi"}, "/var/run/cdi"},
		{nil, "/etc/cdi"},
	} {
		if got := cdiOutputDir(tc.dirs); got != tc.want {
			t.Fatalf("%v: %s != %s", tc.dirs, got, tc.want)
		}
	}
}

func TestGPUHostPreflightCDI(t *testing.T) {
	stubContainerMode(t, false, nil)
	stubCDI(t, nil, nil, true, "570.86.15")
	if err := checkGPUHost(grants.Grant{GPU: true}); err != nil {
		t.Fatalf("toolkit mode checks no CDI: %v", err)
	}
	if err := checkGPUHost(grants.Grant{GPU: true, GPUCDI: true}); err == nil || !strings.Contains(err.Error(), "CDI disabled") {
		t.Fatalf("cdi: %v", err)
	}
}

func TestGPUToolkitWarning(t *testing.T) {
	old := lookToolkit
	t.Cleanup(func() { lookToolkit = old })
	stubCDI(t, []string{"/etc/cdi"}, nil, true, "570.86.15")
	lookToolkit = func() bool { return true }
	if w := GPUHostWarnings(grants.Grant{GPU: true}); len(w) != 0 {
		t.Fatal(w)
	}
	lookToolkit = func() bool { return false }
	w := GPUHostWarnings(grants.Grant{GPU: true})
	if len(w) != 1 || !strings.Contains(w[0], "NVIDIA Container Toolkit") || !strings.Contains(w[0], `[gpu] inject = "cdi"`) || !strings.Contains(w[0], cdiDocURL) {
		t.Fatal(w)
	}
	stubCDI(t, []string{"/etc/cdi"}, []string{cdiDevice}, true, "570.86.15")
	if w := GPUHostWarnings(grants.Grant{GPU: true}); len(w) != 1 || !strings.Contains(w[0], "already resolves "+cdiDevice) {
		t.Fatal(w)
	}
	if w := GPUHostWarnings(grants.Grant{}); len(w) != 0 {
		t.Fatal(w)
	}
}

func cdiFixture(t *testing.T) (string, string, *Info) {
	t.Helper()
	dir := t.TempDir()
	writeSpec(t, dir, "nvidia.json", `{"kind":"nvidia.com/gpu","containerEdits":{"mounts":[{"hostPath":"/usr/lib/libcuda.so.570.86.15"}]}}`)
	stubCDI(t, []string{dir}, []string{cdiDevice}, true, "570.86.15")
	return gpuFixture(t)
}

func TestGPUSwitchToolkitToCDI(t *testing.T) {
	root, id, old := cdiFixture(t)
	if old.GPUState() != GPUAll {
		t.Fatalf("GPU request %s", old.GPUState())
	}
	setCDIInject(t, root)
	if a := Evaluate(root, "default", "img:tag"); !a.GrantApply {
		t.Fatal("GPU mode change not evaluated")
	}
	var out bytes.Buffer
	res, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, &out)
	if err != nil {
		t.Fatal(err)
	}
	c := res.Container
	if c.ID == old.ID || c.GPUState() != GPUCDI || !strings.Contains(out.String(), "GPU injection is now cdi") {
		t.Fatalf("new container %s\n%s", c.GPUState(), out.String())
	}
	onlyContainer(t, root, id)
	if GPUDriverState(*c) != "current" {
		t.Fatalf("driver record: %s", GPUDriverState(*c))
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "create ") && strings.Contains(line, c.Name) && strings.Contains(line, "--device "+cdiDevice) && strings.Contains(line, "--gpus") {
			t.Fatalf("both injections: %s", line)
		}
	}
	if !strings.Contains(string(calls), "--device "+cdiDevice) {
		t.Fatal("no CDI device request")
	}
	if a := Evaluate(root, "default", "img:tag"); a.GrantApply {
		t.Fatal("CDI container evaluated as drift")
	}
}

func TestGPUStartErrorHints(t *testing.T) {
	_, _, c := cdiFixture(t)
	dir := filepath.Dir(dockerBin)
	if err := Stop(c.ID); err != nil {
		t.Fatal(err)
	}
	fail := filepath.Join(dir, "fail-start-"+c.ID)
	if err := os.WriteFile(fail, []byte(`Error response from daemon: could not select device driver "" with capabilities: [[gpu]]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Start(c.ID); err == nil || !strings.Contains(err.Error(), "could not select device driver") || !strings.Contains(err.Error(), `[gpu] inject = "cdi"`) {
		t.Fatalf("toolkit: %v", err)
	}

	cdi := []DeviceRequest{{Driver: "cdi", DeviceIDs: []string{cdiDevice}}}
	c.DeviceRequests = &cdi
	c.State = "exited"
	stubCDI(t, []string{t.TempDir()}, nil, true, "570.86.15")
	err := gpuStartError(*c, errors.New("unresolvable CDI devices nvidia.com/gpu=all"))
	if err == nil || !strings.Contains(err.Error(), "unresolvable CDI devices") || !strings.Contains(err.Error(), "nvidia-ctk cdi generate") {
		t.Fatalf("cdi: %v", err)
	}
	if err := gpuStartError(Info{}, errors.New("x")); err.Error() != "x" {
		t.Fatal(err)
	}
}

func TestGPUDriverRecoveryCDIStaleSpecKeepsContainer(t *testing.T) {
	root, _, c := cdiFixture(t)
	setCDIInject(t, root)
	c, err := applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.GPUState() != GPUCDI || !c.Running() {
		t.Fatalf("%s %s", c.GPUState(), c.State)
	}
	// Driver upgraded, spec not regenerated: keep the container running.
	stubCDI(t, []string{t.TempDir()}, []string{cdiDevice}, true, "580.65.06")
	writeSpec(t, cdiDirsForTest(t), "nvidia.yaml", "kind: nvidia.com/gpu\n/usr/lib/libcuda.so.570.86.15\n")
	err = recoverGPUDriver(c, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "does not match host driver 580.65.06") {
		t.Fatalf("err %v", err)
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if strings.Contains(string(calls), "stop "+c.ID) {
		t.Fatal("container stopped with a stale spec")
	}
}

// setCDIInject switches config.toml [gpu] inject to "cdi" for a gpu = true grant.
func setCDIInject(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(grants.SetGPUInjectForTest("cdi"))
	setGPUGrant(t, root, true)
}

func cdiDirsForTest(t *testing.T) string {
	t.Helper()
	dirs, err := cdiSpecDirs()
	if err != nil || len(dirs) != 1 {
		t.Fatal(dirs, err)
	}
	return dirs[0]
}
