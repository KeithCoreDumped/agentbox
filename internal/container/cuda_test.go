//go:build linux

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
)

// fakeToolkit creates a canonical Toolkit directory whose nvcc reports v.
func fakeToolkit(t *testing.T, v string) string {
	t.Helper()
	dir := filepath.Join(canonicalTempDir(t), "cuda-"+v)
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\necho 'nvcc: NVIDIA (R) Cuda compiler driver'\necho 'Cuda compilation tools, release " + v + ", V" + v + ".1'\n"
	if err := os.WriteFile(filepath.Join(dir, "bin", "nvcc"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// setHostCUDA makes *dir the host default Toolkit ("" for none).
func setHostCUDA(t *testing.T, dir *string) {
	t.Helper()
	oldToolkit, oldHost := cudaToolkit, hostCUDA
	hostCUDA = func(grants.Grant) (string, string) {
		if *dir == "" {
			return "", "no host CUDA Toolkit at /usr/local/cuda; gpu = true provides devices and driver libraries, not a compiler"
		}
		return *dir, ""
	}
	cudaToolkit = func(g grants.Grant) (string, error) {
		if g.GPU && g.CUDA == "" {
			d, _ := hostCUDA(g)
			return d, nil
		}
		return grants.Grant.CUDAToolkit(g)
	}
	t.Cleanup(func() { cudaToolkit, hostCUDA = oldToolkit, oldHost })
}

func writeGrant(t *testing.T, root, body string) {
	t.Helper()
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf("workspace = %q\n%s\n", root, body)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func lastCreate(t *testing.T) string {
	t.Helper()
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	create := ""
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "create ") {
			create = line
		}
	}
	return create
}

func hasHostMount(c *Info, src, dst string) bool {
	for _, m := range c.HostMounts {
		if m.Type == "bind" && m.Source == src && m.Target == dst && m.ReadOnly {
			return true
		}
	}
	return false
}

func TestCUDACreateMountsEnvAndLinker(t *testing.T) {
	host := ""
	setHostCUDA(t, &host)
	root, _, _ := unifiedFixture(t)
	host = fakeToolkit(t, "13.2")
	writeGrant(t, root, "gpu = true")
	c, err := applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.Labels[LabelCUDA] != host || !hasHostMount(c, host, host) || !hasHostMount(c, host, "/usr/local/cuda") {
		t.Fatalf("label %q mounts %+v", c.Labels[LabelCUDA], c.HostMounts)
	}
	create := lastCreate(t)
	if !strings.Contains(create, "-e CUDA_HOME=/usr/local/cuda") || !strings.Contains(create, ":/sbin:/bin:/usr/local/cuda/bin ") || strings.Contains(create, "--env CUDA_HOME ") {
		t.Fatalf("create env: %s", create)
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if !strings.Contains(string(calls), "exec -u 0 "+c.ID+" ldconfig") {
		t.Fatal("ldconfig not run after ensure-user")
	}
	if a := Evaluate(root, "default", "img:tag"); a.GrantApply || a.Blocked {
		t.Fatalf("recorded CUDA mounts must not look like drift: %+v", a.Findings)
	}
	s := CUDAStateOf(*c, grants.Grant{GPU: true})
	if s.Rebuild || s.Missing || s.Version != "13.2, V13.2.1" {
		t.Fatalf("state %+v", s)
	}

	// Disabling GPU revokes mounts, label and environment.
	writeGrant(t, root, "gpu = false")
	c, err = applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	create = lastCreate(t)
	if c.Labels[LabelCUDA] != "" || hasHostMount(c, host, "/usr/local/cuda") || !strings.Contains(create, "--env CUDA_HOME ") || strings.Contains(create, "/usr/local/cuda/bin") {
		t.Fatalf("GPU off kept CUDA: %s", create)
	}
	if !strings.Contains(create, "--label agentbox.cuda= ") {
		t.Fatal("snapshot label not cleared")
	}
}

func TestCUDAWithoutToolkit(t *testing.T) {
	host := ""
	setHostCUDA(t, &host)
	root, _, c := gpuFixture(t)
	create := lastCreate(t)
	if c.Labels[LabelCUDA] != "" || strings.Contains(create, "/usr/local/cuda") || !strings.Contains(create, "--env CUDA_HOME ") {
		t.Fatalf("create without Toolkit: %s", create)
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "exec -u 0 ") && strings.HasSuffix(line, " ldconfig") {
			t.Fatal("ldconfig ran without a Toolkit")
		}
	}
	g, _ := grants.Load(root, "default")
	s := CUDAStateOf(*c, g)
	if !s.Applicable || s.Rebuild || s.Missing {
		t.Fatalf("state %+v", s)
	}
	if _, note := s.Note(); note != "" {
		t.Fatal(note)
	}
	if lines := s.Lines(); lines[0][1] != "none" || !strings.Contains(lines[1][1], "not a compiler") || lines[2][1] != "yes" {
		t.Fatal(lines)
	}
	if (CUDAStateOf(*c, grants.Grant{})).Applicable {
		t.Fatal("non-GPU workspace without a label reports CUDA")
	}
}

func TestCUDAHostDefaultDriftNeedsGrantApply(t *testing.T) {
	host := ""
	setHostCUDA(t, &host)
	root, _, _ := unifiedFixture(t)
	first := fakeToolkit(t, "13.2")
	host = first
	writeGrant(t, root, "gpu = true")
	old, err := applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	digest := old.GrantsDigest()

	host = fakeToolkit(t, "13.4")
	a := Evaluate(root, "default", "img:tag")
	if a.GrantApply || a.Blocked || !strings.Contains(a.Messages()+fmt.Sprint(a.Findings), "agentbox grant apply") {
		t.Fatalf("drift: grant apply=%v findings=%+v", a.GrantApply, a.Findings)
	}
	c, err := Upgrade(root, "default", "img:tag", Options{}, io.Discard)
	if err != nil || c.ID != old.ID {
		t.Fatalf("upgrade replaced the container on host drift: %v", err)
	}
	c, err = applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.ID == old.ID || c.Labels[LabelCUDA] != host || c.GrantsDigest() != digest || !hasHostMount(c, host, "/usr/local/cuda") || hasHostMount(c, first, first) {
		t.Fatalf("rebuild %+v", c.Labels)
	}
	if c.SnapshotImage() == "" {
		t.Fatal("rebuild did not keep the writable layer")
	}
	if a := Evaluate(root, "default", "img:tag"); a.GrantApply || strings.Contains(fmt.Sprint(a.Findings), "CUDA") {
		t.Fatalf("after rebuild: %+v", a.Findings)
	}
}

func TestCUDADiagnostics(t *testing.T) {
	host := ""
	setHostCUDA(t, &host)
	gone := filepath.Join(canonicalTempDir(t), "cuda-12.0")
	a, b := fakeToolkit(t, "13.2"), fakeToolkit(t, "13.4")
	gpu := grants.Grant{GPU: true}
	for _, tc := range []struct {
		name, label, host string
		rebuild, missing  bool
	}{
		{"current", a, a, false, false},
		{"host default changed", a, b, true, false},
		{"no label but host Toolkit", "", a, true, false},
		{"label but host has none", a, "", true, false},
		{"recorded source missing", gone, a, false, true},
		{"no Toolkit anywhere", "", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host = tc.host
			c := Info{Labels: map[string]string{LabelCUDA: tc.label}}
			s := CUDAStateOf(c, gpu)
			if s.Rebuild != tc.rebuild || s.Missing != tc.missing {
				t.Fatalf("%+v", s)
			}
			blocked, note := s.Note()
			if blocked != tc.missing || (tc.rebuild || tc.missing) != strings.Contains(note, "`agentbox grant apply`") {
				t.Fatalf("note %v %q", blocked, note)
			}
			if lines := s.Lines(); (lines[2][1] == "yes") == (tc.rebuild || tc.missing) {
				t.Fatal(lines)
			}
			if tc.label == a && !tc.missing && !strings.Contains(s.Lines()[0][1], "nvcc 13.2, V13.2.1") {
				t.Fatal(s.Lines())
			}
		})
	}
	// An explicit key change is a digest change, not a host-default rebuild.
	if s := CUDAStateOf(Info{Labels: map[string]string{LabelCUDA: a}}, grants.Grant{GPU: true, CUDA: b}); s.Rebuild {
		t.Fatal("explicit cuda reported host drift")
	}
}

func TestCUDAExplicitAndCandidate(t *testing.T) {
	host := ""
	setHostCUDA(t, &host)
	root, id, _ := unifiedFixture(t)
	explicit := fakeToolkit(t, "12.8")
	host = fakeToolkit(t, "13.2")
	writeGrant(t, root, fmt.Sprintf("gpu = true\ncuda = %q", explicit))
	c, err := applyGrant(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.Labels[LabelCUDA] != explicit || !hasHostMount(c, explicit, "/usr/local/cuda") {
		t.Fatalf("explicit toolkit %+v", c.Labels)
	}
	g, err := grants.Load(root, "default")
	if err != nil {
		t.Fatal(err)
	}
	o, err := newCreateOpts(root, "default", id, "img:tag", c.Labels[LabelImageDigest], c.Name, c.Generation(), c.Version(), "snapshot", c.SnapshotImage(), g)
	if err != nil {
		t.Fatal(err)
	}
	o.BaseImage, o.BaseDigest, o.RunDir = c.Labels[LabelImage], c.Labels[LabelImageDigest], c.RunDir()
	o.HelperProtocol = 0
	if err := validateCandidate(*c, o); err != nil {
		t.Fatalf("valid candidate rejected: %v", err)
	}
	writable := *c
	writable.HostMounts = nil
	for _, m := range c.HostMounts {
		if m.Target == "/usr/local/cuda" {
			m.ReadOnly = false
		}
		writable.HostMounts = append(writable.HostMounts, m)
	}
	if err := validateCandidate(writable, o); err == nil || !strings.Contains(err.Error(), "CUDA") {
		t.Fatalf("writable Toolkit mount accepted: %v", err)
	}
	relabeled := *c
	relabeled.Labels = map[string]string{}
	for k, v := range c.Labels {
		relabeled.Labels[k] = v
	}
	relabeled.Labels[LabelCUDA] = host
	if err := validateCandidate(relabeled, o); err == nil || !strings.Contains(err.Error(), "CUDA") {
		t.Fatalf("label mismatch accepted: %v", err)
	}
	extra := *c
	extra.HostMounts = append(append([]homes.Mount(nil), c.HostMounts...), homes.Mount{Type: "bind", Source: host, Target: host, ReadOnly: true})
	if err := validateCandidate(extra, o); err == nil || !strings.Contains(err.Error(), "unexpected mount") {
		t.Fatalf("unrecorded Toolkit mount accepted: %v", err)
	}
	// The explicit key is part of the digest; removing it requests an upgrade.
	writeGrant(t, root, "gpu = true")
	if a := Evaluate(root, "default", "img:tag"); !a.GrantApply {
		t.Fatal("removing cuda did not request upgrade")
	}
	c, err = applyGrant(root)
	if err != nil || c.Labels[LabelCUDA] != host {
		t.Fatalf("default after removing cuda: %v %+v", err, c)
	}
}

func TestCUDAMissingSourceBlocksSessions(t *testing.T) {
	host := ""
	setHostCUDA(t, &host)
	root, id, _ := unifiedFixture(t)
	host = fakeToolkit(t, "13.2")
	writeGrant(t, root, "gpu = true")
	if _, err := applyGrant(root); err != nil {
		t.Fatal(err)
	}
	source, backup := host, host+"-backup"
	if err := os.Rename(source, backup); err != nil {
		t.Fatal(err)
	}
	a := Evaluate(root, "default", "img:tag")
	if !a.Blocked || !strings.Contains(a.Messages(), "agentbox grant apply") {
		t.Fatalf("missing Toolkit source: %+v", a.Findings)
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err == nil || !strings.Contains(err.Error(), "CUDA Toolkit") {
		t.Fatalf("managed call with missing Toolkit: %v", err)
	}
	// Docker cannot start the stopped container without its bind source.
	old := onlyContainer(t, root, id)
	if err := Stop(old.ID); err != nil {
		t.Fatal(err)
	}
	failStart := filepath.Join(filepath.Dir(dockerBin), "fail-start-"+old.ID)
	if err := os.WriteFile(failStart, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	host = ""
	clearCalls(t)
	if _, err := applyGrant(root); err == nil || !strings.Contains(err.Error(), "starting stopped container") {
		t.Fatalf("expected /tmp transfer to fail before replacing the container: %v", err)
	}
	infos, err := ListWorkspace(id)
	if err != nil || len(infos) != 1 || infos[0].ID != old.ID || infos[0].Running() {
		t.Fatalf("failed transfer changed the old container: %+v, %v", infos, err)
	}
	st, err := envstate.Load(id)
	if err != nil || st == nil || st.ContainerID != old.ID || st.Operation == nil || st.Operation.Status != envstate.StatusFailed {
		t.Fatalf("failed transfer did not retain the active container and retry journal: %+v, %v", st, err)
	}
	if calls := readCalls(t); strings.Contains(calls, "commit ") || strings.Contains(calls, "create ") {
		t.Fatalf("failed transfer attempted replacement: %s", calls)
	}

	// Restoring the bind source lets Docker start the old container and
	// transfer its /tmp. Discovery still reports no default Toolkit.
	if err := os.Rename(backup, source); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(failStart); err != nil {
		t.Fatal(err)
	}
	c, err := applyGrant(root)
	if err != nil || c.ID == old.ID || c.Labels[LabelCUDA] != "" || c.SnapshotImage() == "" {
		t.Fatalf("rebuild after missing Toolkit: %v %+v", err, c)
	}
	onlyContainer(t, root, id)
	if a := Evaluate(root, "default", "img:tag"); a.Blocked {
		t.Fatalf("still blocked: %+v", a.Findings)
	}
}

func TestCUDAClearedEnv(t *testing.T) {
	env := withoutClearedEnv([]string{"CUDA_HOME=/host/cuda", "CUDA_HOME", "CONDARC=/x", "PATH=/bin", "CUDA_HOMEX=1"})
	if strings.Join(env, " ") != "PATH=/bin CUDA_HOMEX=1" {
		t.Fatal(env)
	}
}
