package grants

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cudaFixture creates canonical Toolkit directories and points the host
// default at a symlink to the first one.
func cudaFixture(t *testing.T, versions ...string) (string, []string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, v := range versions {
		dir := filepath.Join(base, "cuda-"+v)
		if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "bin", "nvcc"), []byte("#!/bin/sh\necho 'Cuda compilation tools, release "+v+", V"+v+".1'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, dir)
	}
	link := filepath.Join(base, "cuda")
	if len(dirs) > 0 {
		if err := os.Symlink(dirs[0], link); err != nil {
			t.Fatal(err)
		}
	}
	oldOS, oldDefault, oldDistro, oldHome := hostOS, hostCUDADefault, hostDistroNVCC, hostHome
	hostOS, hostCUDADefault, hostDistroNVCC = "linux", link, filepath.Join(base, "usr-bin-nvcc")
	hostHome = func() (string, error) { return "/home/alice", nil }
	t.Cleanup(func() { hostOS, hostCUDADefault, hostDistroNVCC, hostHome = oldOS, oldDefault, oldDistro, oldHome })
	return link, dirs
}

func cudaDoc(body string) []byte {
	return []byte(fmt.Sprintf("workspace = %q\n%s\n", testWorkspace, body))
}

func TestCUDAParse(t *testing.T) {
	link, dirs := cudaFixture(t, "13.2", "12.8")
	g, err := Parse(cudaDoc(fmt.Sprintf("gpu = true\ncuda = %q", dirs[1])), testWorkspace)
	if err != nil || g.CUDA != dirs[1] || g.Empty() {
		t.Fatalf("%+v %v", g, err)
	}
	if got, err := g.CUDAToolkit(); err != nil || got != dirs[1] {
		t.Fatalf("explicit toolkit %q %v", got, err)
	}
	s, err := SnapshotOf(g)
	if err != nil || s.CUDA != dirs[1] {
		t.Fatalf("snapshot %+v %v", s, err)
	}
	other := g
	other.CUDA = dirs[0]
	if Digest(g) == Digest(Grant{GPU: true}) || Digest(g) == Digest(other) {
		t.Fatal("explicit cuda must change the digest")
	}

	noNVCC := filepath.Join(filepath.Dir(dirs[0]), "empty")
	if err := os.MkdirAll(noNVCC, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ body, want string }{
		{fmt.Sprintf("gpu = true\ncuda = %q", link), "symlink"},
		{fmt.Sprintf("gpu = true\ncuda = %q", noNVCC), "bin/nvcc"},
		{"gpu = true\ncuda = \"relative/cuda\"", "absolute"},
		{fmt.Sprintf("cuda = %q", dirs[0]), "cuda requires gpu = true"},
		{fmt.Sprintf("gpu = false\ncuda = %q", dirs[0]), "cuda requires gpu = true"},
		{"gpu = true\ncuda = true", "cuda must be a string"},
		{fmt.Sprintf("gpu = true\n[[mount]]\npath = \"/unused\"\ncuda = %q", dirs[0]), "移到所有表之前"},
		{fmt.Sprintf("gpu = true\ncuda = %q\n[[mount]]\npath = %q", dirs[0], filepath.Dir(dirs[0])), "overlaps grant mount"},
	} {
		if _, err := Parse(cudaDoc(tc.body), testWorkspace); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.body, err, tc.want)
		}
	}
	hostOS = "darwin"
	if _, err := Parse(cudaDoc(fmt.Sprintf("cuda = %q", dirs[0])), testWorkspace); err == nil || !strings.Contains(err.Error(), "Linux") {
		t.Fatalf("non-Linux cuda: %v", err)
	}
}

func TestCUDADefaultIsHostStateNotDigest(t *testing.T) {
	link, dirs := cudaFixture(t, "13.2", "13.0")
	doc := cudaDoc("gpu = true")
	g, err := Parse(doc, testWorkspace)
	if err != nil || g.CUDA != "" {
		t.Fatalf("%+v %v", g, err)
	}
	digest := Digest(g)
	if digest != Digest(Grant{GPU: true}) {
		t.Fatal("unset cuda changed the digest")
	}
	if got, _ := g.CUDAToolkit(); got != dirs[0] {
		t.Fatalf("default toolkit %q, want resolved %q", got, dirs[0])
	}
	// Switching the host default changes what a rebuild mounts, not the digest.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dirs[1], link); err != nil {
		t.Fatal(err)
	}
	g, err = Parse(doc, testWorkspace)
	if err != nil || Digest(g) != digest {
		t.Fatalf("host default switch changed digest: %v", err)
	}
	if got, _ := g.CUDAToolkit(); got != dirs[1] {
		t.Fatalf("default toolkit %q, want %q", got, dirs[1])
	}
	if got, _ := (Grant{}).CUDAToolkit(); got != "" {
		t.Fatalf("toolkit without GPU: %q", got)
	}

	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if dir, reason := g.HostCUDA(); dir != "" || !strings.Contains(reason, "not a compiler") {
		t.Fatalf("missing default: %q %q", dir, reason)
	}
	if err := os.WriteFile(hostDistroNVCC, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if dir, reason := g.HostCUDA(); dir != "" || !strings.Contains(reason, "nvidia-cuda-toolkit") {
		t.Fatalf("distribution package: %q %q", dir, reason)
	}
	if got, err := g.CUDAToolkit(); got != "" || err != nil {
		t.Fatalf("missing default must not fail: %q %v", got, err)
	}
}

func TestCUDATemplateBeforeTables(t *testing.T) {
	text := Template(testWorkspace, "linux")
	if i := strings.Index(text, "# cuda = "); i < 0 || i > strings.Index(text, "# [[mount]]") {
		t.Fatal("cuda example must precede tables")
	}
	if strings.Contains(Template(testWorkspace, "darwin"), "# cuda = ") {
		t.Fatal("macOS cuda example")
	}
}
