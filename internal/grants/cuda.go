package grants

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// CUDAGuestRoot is the container path every mounted Toolkit also appears at,
// so tools that default to /usr/local/cuda find it.
const CUDAGuestRoot = "/usr/local/cuda"

// Host locations of the default Toolkit and of the distribution package's
// nvcc; tests point them at fixtures.
var (
	hostCUDADefault = CUDAGuestRoot
	hostDistroNVCC  = "/usr/bin/nvcc"
)

// CUDAToolkit returns the host Toolkit directory a container created from g
// mounts read-only: the explicit cuda key, otherwise the resolved host
// /usr/local/cuda. "" means none. Only the explicit key can fail; Digest
// never calls this, so host Toolkit changes do not make containers stale.
func (g Grant) CUDAToolkit() (string, error) {
	if !g.GPU {
		return "", nil
	}
	if g.CUDA != "" {
		if err := g.checkCUDADir(g.CUDA); err != nil {
			return "", err
		}
		return g.CUDA, nil
	}
	dir, _ := g.HostCUDA()
	return dir, nil
}

// HostCUDA resolves the host default Toolkit for g, or "" with the reason
// none would be mounted. It ignores the explicit cuda key.
func (g Grant) HostCUDA() (dir, reason string) {
	if hostOS != "linux" {
		return "", "CUDA Toolkit passthrough requires a Linux host"
	}
	resolved, err := filepath.EvalSymlinks(hostCUDADefault)
	if err != nil {
		if fi, serr := os.Stat(hostDistroNVCC); serr == nil && fi.Mode().IsRegular() {
			return "", fmt.Sprintf("%s is absent; the distribution nvidia-cuda-toolkit package installs nvcc under /usr/bin without a mountable Toolkit directory and is not supported", hostCUDADefault)
		}
		return "", fmt.Sprintf("no host CUDA Toolkit at %s; gpu = true provides devices and driver libraries, not a compiler", hostCUDADefault)
	}
	if err := g.checkCUDADir(resolved); err != nil {
		return "", fmt.Sprintf("host %s (%s) is not mounted: %v", hostCUDADefault, resolved, err)
	}
	return resolved, ""
}

func parseCUDA(value string, g Grant) (string, error) {
	if hostOS != "linux" {
		return "", errors.New("cuda is only supported on Linux hosts")
	}
	if !g.GPU {
		return "", errors.New(`cuda requires gpu = true, "toolkit" or "cdi"`)
	}
	if value == "" {
		return "", errors.New("cuda is empty")
	}
	if err := g.checkCUDADir(value); err != nil {
		return "", err
	}
	return value, nil
}

// checkCUDADir accepts a canonical Toolkit directory containing bin/nvcc
// that can be mounted at its own path and at /usr/local/cuda.
func (g Grant) checkCUDADir(dir string) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("cuda %q must be an absolute path", dir)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("cuda %q: %w", dir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("cuda %q is a symlink; use the Toolkit directory it resolves to", dir)
	}
	if err := checkAbsoluteCanonical(dir, "cuda"); err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("cuda %q is not a directory", dir)
	}
	nvcc, err := os.Stat(filepath.Join(dir, "bin", "nvcc"))
	if err != nil || !nvcc.Mode().IsRegular() {
		return fmt.Errorf("cuda %q does not contain bin/nvcc", dir)
	}
	if reason := rejectedSource(dir); reason != "" {
		return fmt.Errorf("cuda %q is not allowed (%s)", dir, reason)
	}
	if dir != CUDAGuestRoot && overlap(dir, CUDAGuestRoot) {
		return fmt.Errorf("cuda %q overlaps %s", dir, CUDAGuestRoot)
	}
	if g.Workspace != "" && overlap(dir, g.Workspace) {
		return fmt.Errorf("cuda %q overlaps the workspace root %s", dir, g.Workspace)
	}
	if home, err := hostHome(); err == nil && overlap(dir, home) {
		return fmt.Errorf("cuda %q overlaps reserved path %s", dir, home)
	}
	for _, m := range g.Mounts {
		if overlap(dir, m.Path) {
			return fmt.Errorf("cuda %q overlaps grant mount %q", dir, m.Path)
		}
	}
	return nil
}
