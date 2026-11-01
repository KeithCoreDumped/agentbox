package container

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/mountspec"
)

// LabelCUDA records the host CUDA Toolkit directory mounted at create. It is
// host state, like the conda prefix: absent from the grant digest, and the
// only source for later mount validation and diagnostics.
const LabelCUDA = "agentbox.cuda"

// cudaToolkit and hostCUDA resolve host Toolkits; tests replace them.
var (
	cudaToolkit = grants.Grant.CUDAToolkit
	hostCUDA    = grants.Grant.HostCUDA
	cudaVersion = nvccVersion
)

// cudaMounts are the read-only binds for a Toolkit directory: its own path,
// so recorded build paths match the host, and /usr/local/cuda.
func cudaMounts(dir string) []LiveMount {
	if dir == "" {
		return nil
	}
	out := []LiveMount{{Type: "bind", Source: dir, Destination: dir, Mode: "ro"}}
	if dir != grants.CUDAGuestRoot {
		out = append(out, LiveMount{Type: "bind", Source: dir, Destination: grants.CUDAGuestRoot, Mode: "ro"})
	}
	return out
}

func recordedCUDAMounts(c *Info) []LiveMount {
	if c == nil {
		return nil
	}
	return cudaMounts(c.Labels[LabelCUDA])
}

// plannedCUDAMounts is what a container created now from g would mount.
func plannedCUDAMounts(g grants.Grant) ([]LiveMount, error) {
	dir, err := cudaToolkit(g)
	if err != nil {
		return nil, err
	}
	return cudaMounts(dir), nil
}

// cudaCreateArgs mounts the Toolkit and sets CUDA_HOME. Without a Toolkit a
// bare --env clears CUDA_HOME a snapshot may inherit (see runDocker).
func cudaCreateArgs(dir string) []string {
	if dir == "" {
		return []string{"--env", "CUDA_HOME"}
	}
	var args []string
	for _, m := range cudaMounts(dir) {
		args = append(args, "--mount", mountspec.Bind(m.Source, m.Destination, true))
	}
	return append(args, "-e", "CUDA_HOME="+grants.CUDAGuestRoot)
}

// cudaPath is appended to the container PATH so the Toolkit never shadows
// other commands.
func cudaPath(dir string) string {
	if dir == "" {
		return ""
	}
	return ":" + grants.CUDAGuestRoot + "/bin"
}

func cudaMount(got LiveMount, recorded string) bool {
	for _, m := range cudaMounts(recorded) {
		if got.Type == m.Type && got.Source == m.Source && got.Destination == m.Destination && got.Mode == "ro" {
			return true
		}
	}
	return false
}

// validateCUDACandidate requires the readonly Toolkit mounts recorded in the
// label, and a label that agrees with the grant and the resolved Toolkit.
func validateCUDACandidate(c Info, o createOpts) error {
	recorded := c.Labels[LabelCUDA]
	if recorded != "" && !o.Grant.GPU {
		return fmt.Errorf("unexpected CUDA Toolkit label")
	}
	want := o.CUDA
	if want == "" {
		want = o.Grant.CUDA
	}
	if want != "" && recorded != want {
		return fmt.Errorf("CUDA Toolkit label %q does not match %q", recorded, want)
	}
	for _, want := range cudaMounts(recorded) {
		found := false
		for _, got := range c.HostMounts {
			if got.Type == "bind" && got.Source == want.Source && got.Target == want.Destination && got.ReadOnly {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("missing readonly CUDA Toolkit mount %s", want.Destination)
		}
	}
	return nil
}

// refreshCUDALinker runs ldconfig once as root after the user is ensured, so
// /etc/ld.so.conf.d/zz-agentbox-cuda.conf picks up the mounted Toolkit. The
// cache lives in the writable layer and the library path never changes for a
// container, so starts do not repeat it. Failure only warns.
func refreshCUDALinker(c Info, w io.Writer) {
	if c.Labels[LabelCUDA] == "" {
		return
	}
	if _, err := execRoot(c.ID, []string{"ldconfig"}); err != nil {
		fmt.Fprintf(w, "agentbox: warning: ldconfig for the CUDA Toolkit failed: %v\n", err)
	}
}

// CUDAState is the status/doctor view of the Toolkit passthrough. It only
// reads labels and host files; nvcc runs on the host, never in the container.
type CUDAState struct {
	Applicable bool
	Mounted    string
	Version    string
	Host       string
	HostReason string
	Missing    bool
	Rebuild    bool
}

// CUDAStateOf compares the Toolkit recorded at create with what a rebuild
// would mount now: the explicit cuda key, else the host default.
func CUDAStateOf(c Info, g grants.Grant) CUDAState {
	s := CUDAState{Mounted: c.Labels[LabelCUDA]}
	s.Applicable = g.GPU || s.Mounted != ""
	if !s.Applicable {
		return s
	}
	if s.Mounted != "" {
		if fi, err := os.Stat(s.Mounted); err != nil || !fi.IsDir() {
			s.Missing = true
		} else {
			s.Version = cudaVersion(s.Mounted)
		}
	}
	if g.GPU {
		if g.CUDA != "" {
			s.Host = g.CUDA
		} else {
			s.Host, s.HostReason = hostCUDA(g)
		}
	} else {
		s.HostReason = "gpu = false"
	}
	// Changing the explicit key or the GPU switch changes the grant digest and
	// already requests an ordinary upgrade; only host default drift needs this.
	s.Rebuild = g.GPU && g.CUDA == "" && !s.Missing && s.Mounted != s.Host
	return s
}

// Note is the single status/doctor message for a Toolkit that cannot be
// used or differs from the host default; "" when neither.
func (s CUDAState) Note() (blocked bool, message string) {
	switch {
	case s.Missing:
		return true, fmt.Sprintf("CUDA Toolkit %s recorded at create is missing on the host; the container cannot start; run `agentbox upgrade --rebuild`; if it cannot start the old container to check mounts, restore the directory or run `agentbox reset`", s.Mounted)
	case s.Rebuild:
		return false, fmt.Sprintf("CUDA Toolkit mounted %s differs from host %s; run `agentbox upgrade --rebuild` (snapshot rebuild, keeps the writable layer)", dashNone(s.Mounted), dashNone(s.Host))
	}
	return false, ""
}

// Lines are the status --details rows: mounted Toolkit and nvcc version,
// host default, and whether they match.
func (s CUDAState) Lines() [][2]string {
	if !s.Applicable {
		return nil
	}
	mounted := "none"
	if s.Mounted != "" {
		mounted = s.Mounted + " (nvcc " + s.Version + ")"
		if s.Missing {
			mounted = s.Mounted + " (missing on host)"
		}
	}
	host := dashNone(s.Host)
	if s.Host == "" && s.HostReason != "" {
		host = "none (" + s.HostReason + ")"
	}
	match := "yes"
	if s.Missing || s.Rebuild {
		match = "no; run `agentbox upgrade --rebuild`"
	}
	return [][2]string{{"CUDA Toolkit", mounted}, {"host CUDA Toolkit", host}, {"CUDA Toolkit current", match}}
}

func dashNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// cudaRebuild reports whether `upgrade --rebuild` must snapshot-rebuild c so
// it mounts the current host Toolkit.
func cudaRebuild(root, profile string, c *Info) bool {
	if c == nil {
		return false
	}
	g, err := grants.LoadWithConda(root, profile, recordedCondaPrefix(c))
	if err != nil {
		return false
	}
	s := CUDAStateOf(*c, g)
	return s.Rebuild || s.Missing
}

// nvccVersion reports "13.2, V13.2.78" from `nvcc --version`, or "unknown".
func nvccVersion(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, filepath.Join(dir, "bin", "nvcc"), "--version").Output()
	if err != nil {
		return "unknown"
	}
	for _, line := range strings.Split(string(out), "\n") {
		if _, v, ok := strings.Cut(line, "release "); ok {
			return strings.TrimSpace(v)
		}
	}
	return "unknown"
}

// cudaShadowMounts are the planned Toolkit mounts that need a shadow check.
// Replacing an existing bind hides only its mount point: docker commit never
// copies mounted content into the snapshot.
func cudaShadowMounts(old []LiveMount, g grants.Grant) []LiveMount {
	planned, err := plannedCUDAMounts(g)
	if err != nil {
		return nil
	}
	var out []LiveMount
	for _, want := range planned {
		replaced := false
		for _, have := range old {
			if have.Type == "bind" && have.key() == want.key() {
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, want)
		}
	}
	return out
}
