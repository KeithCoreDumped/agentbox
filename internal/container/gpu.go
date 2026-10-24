package container

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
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

func driverPath(c Info) string { return filepath.Join(paths.RunDir(c.Name), "gpu-driver") }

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
	recorded, err := os.ReadFile(driverPath(c))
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
	held, err := heldExecLocks(c.Name)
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
	if err := writeRunMetadata(paths.RunDir(c.Name), c.Workspace(), c.Profile(), c.WorkspaceID(), image, c.Generation(), ver, source); err != nil {
		return err
	}
	if err := startContainer(*c, w); err != nil {
		return err
	}
	if err := ensureContainerUser(c.ID, w); err != nil {
		return err
	}
	c.State = "running"
	refreshProxyInfo(c)
	startReaper(c.Name, w)
	return nil
}

func gpuStartError(err error) error {
	return fmt.Errorf("%w; host must install and configure NVIDIA Container Toolkit; or set `gpu = false` and run `agentbox upgrade`", err)
}

func hasNewMounts(old []LiveMount, g grants.Grant, root, runDir, home string) bool {
	for _, want := range plannedMounts(g, root, runDir, home) {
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
