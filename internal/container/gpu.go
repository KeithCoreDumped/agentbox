package container

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

// DeviceRequest is Docker's GPU device authorization, read independently of labels.
type DeviceRequest struct {
	Driver       string
	Count        int
	DeviceIDs    []string
	Capabilities [][]string
	Options      map[string]string
}

const (
	GPUOff      = "off"
	GPUAll      = "all"
	GPUMismatch = "mismatch"
	GPUUnknown  = "unknown"
)

func ExpectedGPU(enabled bool) string {
	if enabled {
		return GPUAll
	}
	return GPUOff
}

func (c Info) GPUState() string {
	if c.DeviceRequests == nil {
		return GPUUnknown
	}
	r := *c.DeviceRequests
	if len(r) == 0 {
		return GPUOff
	}
	if len(r) != 1 {
		return GPUMismatch
	}
	d := r[0]
	if d.Count != -1 || len(d.DeviceIDs) != 0 || len(d.Options) != 0 || (d.Driver != "" && d.Driver != "nvidia") {
		return GPUMismatch
	}
	for _, group := range d.Capabilities {
		for _, cap := range group {
			if cap == "gpu" {
				return GPUAll
			}
		}
	}
	return GPUMismatch
}

var readGPUDriver = func() (string, error) {
	b, err := os.ReadFile("/proc/driver/nvidia/version")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(strings.SplitN(string(b), "\n", 2)[0]), nil
}

func driverPath(c Info) string { return filepath.Join(c.RunDir(), "gpu-driver") }

func recordGPUDriver(c Info) {
	if c.GPUState() != GPUAll {
		return
	}
	v, err := readGPUDriver()
	if err != nil || v == "" {
		_ = os.Remove(driverPath(c))
		return
	}
	if err := atomicfile.Write(driverPath(c), []byte(v+"\n"), 0600); err != nil {
		_ = os.Remove(driverPath(c))
	}
}

// GPUDriverState only reads host metadata. It does not probe or start containers.
func GPUDriverState(c Info) string {
	if c.GPUState() != GPUAll {
		return "not applicable"
	}
	v, err := readGPUDriver()
	if err != nil || v == "" {
		return GPUUnknown
	}
	// Older containers see the run dir root: never follow a planted link.
	recorded, err := rundir.ReadRegularFile(c.RunDir(), filepath.Base(driverPath(c)), 4096)
	if err != nil || strings.TrimSpace(string(recorded)) == "" {
		return GPUUnknown
	}
	if strings.TrimSpace(string(recorded)) != v {
		return "driver changed; container restart required"
	}
	return "current"
}

// Called under the provisioning lock before a session starts. Existing exec
// locks are never interrupted, even when a host driver update needs a restart.
func recoverGPUDriver(c *Info, w io.Writer) error {
	if !c.Running() || GPUDriverState(*c) != "driver changed; container restart required" {
		return nil
	}
	held, err := heldExecLocks(*c)
	if err != nil {
		return err
	}
	if len(held) > 0 {
		return fmt.Errorf("host NVIDIA driver changed; container restart required; end active sessions and retry")
	}
	fmt.Fprintln(w, "agentbox: host NVIDIA driver changed; restarting idle container")
	if err := Stop(c.ID); err != nil {
		return err
	}
	c.State = "exited"
	st, err := envstate.Load(c.WorkspaceID())
	if err != nil {
		return err
	}
	ver := AppliedVersion(c.WorkspaceID(), *c)
	image, source := c.Image, metadataSource(ver, c.SnapshotImage())
	if st != nil {
		if st.BaseImage != "" {
			image = st.BaseImage
		}
		if g, ok := st.Active(); ok && g.SnapshotSource != "" {
			source = g.SnapshotSource
		}
	}
	if err := writeRunMetadata(c.RunDir(), c.SplitRun(), c.Workspace(), c.Profile(), c.WorkspaceID(), image, c.Generation(), ver, source); err != nil {
		return err
	}
	if err := startContainer(*c, w); err != nil {
		return err
	}
	if err := ensureContainerUser(c.ID, w); err != nil {
		return err
	}
	c.State = "running"
	installWSLRegStub(*c, w)
	refreshProxyInfo(c)
	startReaper(*c, w)
	return nil
}

// gpuPlaceholderScript removes NVIDIA Container Toolkit leftovers that docker
// commit copies from a GPU generation's writable layer: empty bind-mount
// targets for tools, driver libraries and GSP firmware, symlinks left without
// a non-empty target, and the emptied firmware directories. Real or currently
// mounted files are never empty, so the rule holds with or without GPU access.
// $1 is a root prefix for tests; ldconfig only refreshes the guest's own cache.
const gpuPlaceholderScript = `r=${1:-}
removed=$(
  { find "$r/usr/bin" -maxdepth 1 -type f -name 'nvidia-*' -size 0
    find "$r/usr/lib" "$r/usr/lib64" -maxdepth 2 -type f \( -name 'libcuda*.so*' -o -name 'libnvidia-*.so*' \) -size 0
    find "$r/usr/lib/firmware/nvidia" -mindepth 2 -maxdepth 2 -type f -name '*.bin' -size 0
  } 2>/dev/null | while IFS= read -r f; do rm -f -- "$f" && printf '%s\n' "$f"; done
  find "$r/usr/lib" "$r/usr/lib64" -maxdepth 2 -type l \( -name 'libcuda*.so*' -o -name 'libnvidia-*.so*' \) 2>/dev/null |
    while IFS= read -r l; do [ -s "$l" ] || { rm -f -- "$l" && printf '%s\n' "$l"; }; done
)
[ -d "$r/usr/lib/firmware/nvidia" ] && find "$r/usr/lib/firmware/nvidia" -depth -type d -empty -delete
[ -n "$removed" ] && printf '%s\n' "$removed"
if [ -n "$removed" ] && [ -z "$r" ]; then ldconfig; fi
exit 0
`

// cleanGPUPlaceholders runs after a snapshot generation starts. Leftovers do
// not grant GPU access, so a failure only warns instead of failing maintenance.
func cleanGPUPlaceholders(c Info, o createOpts, w io.Writer) {
	if o.SnapshotID == "" {
		return
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(dockerBin, "exec", "-u", "0", c.ID, "sh", "-c", gpuPlaceholderScript)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(w, "agentbox: warning: could not remove NVIDIA placeholder files carried by the snapshot: %v\n", dockerError(err, stderr.String()))
		return
	}
	if n := len(strings.FieldsFunc(stdout.String(), func(r rune) bool { return r == '\n' })); n > 0 {
		fmt.Fprintf(w, "agentbox: removed %d empty NVIDIA placeholder files carried by the snapshot\n", n)
	}
}

// dxgDevice is the GPU paravirtualization device of WSL2, which exposes
// the Windows NVIDIA driver without /proc/driver/nvidia.
var dxgDevice = "/dev/dxg"

// checkGPUHost is the read-only host preflight for a grant that requests
// GPUs. It checks only that a host NVIDIA driver is present: a native
// Linux driver (/proc/driver/nvidia/version) or the WSL2 GPU device
// (/dev/dxg). dockerd registers its nvidia device driver when it finds
// nvidia-container-runtime-hook or nvidia-cdi-hook in its own PATH, and
// `docker info` reports neither, so a Docker that cannot satisfy --gpus
// surfaces docker's own start error.
func checkGPUHost() error {
	v, err := readGPUDriver()
	if err == nil && v != "" {
		return nil
	}
	if _, derr := os.Stat(dxgDevice); derr == nil {
		return nil
	}
	if err == nil {
		err = errors.New("/proc/driver/nvidia/version is empty")
	}
	return fmt.Errorf("gpu = true but no host NVIDIA driver was found (%v; no WSL2 %s); install the NVIDIA driver and install and configure NVIDIA Container Toolkit, or set `gpu = false` and run `agentbox grant apply`", err, dxgDevice)
}

func hasNewMounts(old []LiveMount, g grants.Grant, root, runDir, home string) bool {
	for _, want := range append(plannedMounts(g, root, runDir, home), cudaShadowMounts(old, g)...) {
		found := false
		for _, have := range old {
			if have.Destination == want.Destination && have.Source == want.Source && have.Type == want.Type {
				found = true
				break
			}
		}
		if !found {
			return true
		}
	}
	return false
}

// GPUExposureWarnings reports alternate NVIDIA runtime exposure without
// modifying the daemon or launching a probe container.
func GPUExposureWarnings(image string) []string {
	var notes []string
	out, err := runDocker("info", "--format", "{{.DefaultRuntime}}")
	if err == nil && strings.TrimSpace(string(out)) == "nvidia" {
		notes = append(notes, "default runtime is nvidia: even gpu = false may expose GPUs through the NVIDIA runtime")
	}
	if image == "" {
		return notes
	}
	out, err = runDocker("image", "inspect", "--format", "{{json .Config.Env}}", image)
	if err == nil {
		var env []string
		if json.Unmarshal(out, &env) == nil {
			for _, kv := range env {
				if strings.HasPrefix(kv, "NVIDIA_VISIBLE_DEVICES=") {
					notes = append(notes, "image sets NVIDIA_VISIBLE_DEVICES: even gpu = false may expose GPUs through the NVIDIA runtime")
					break
				}
			}
		}
	}
	return notes
}
