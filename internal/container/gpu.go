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
	"regexp"
	"slices"
	"sort"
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
	GPUCDI      = "cdi"
	GPUMismatch = "mismatch"
	GPUUnknown  = "unknown"
)

// cdiDevice is the CDI name requested with [gpu] inject = "cdi"; the CLI records it
// as a DeviceRequest with Driver "cdi".
const cdiDevice = "nvidia.com/gpu=all"

func ExpectedGPU(g grants.Grant) string {
	switch g.GPUMode() {
	case grants.GPUCDI:
		return GPUCDI
	case grants.GPUToolkit:
		return GPUAll
	}
	return GPUOff
}

// GPUOn reports whether an actual request state grants GPUs.
func GPUOn(state string) bool { return state == GPUAll || state == GPUCDI }

func gpuCreateArgs(g grants.Grant) []string {
	switch g.GPUMode() {
	case grants.GPUCDI:
		return []string{"--device", cdiDevice}
	case grants.GPUToolkit:
		return []string{"--gpus", "all"}
	}
	return nil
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
	if d.Driver == "cdi" {
		if d.Count == 0 && len(d.DeviceIDs) == 1 && d.DeviceIDs[0] == cdiDevice && len(d.Options) == 0 && len(d.Capabilities) == 0 {
			return GPUCDI
		}
		return GPUMismatch
	}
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
	if !GPUOn(c.GPUState()) {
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
	if !GPUOn(c.GPUState()) {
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
	if c.GPUState() == GPUCDI {
		// CDI injects what the spec names: a restart with a stale spec fails,
		// so keep the running container until the spec is regenerated.
		if err := checkCDISpec(); err != nil {
			return fmt.Errorf("host NVIDIA driver changed; container restart required: %w", err)
		}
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
// GPUs. It checks that a host NVIDIA driver is present: a native Linux
// driver (/proc/driver/nvidia/version) or the WSL2 GPU device (/dev/dxg).
// For the Toolkit mode dockerd registers its nvidia device driver when it
// finds nvidia-container-runtime-hook or nvidia-cdi-hook in its own PATH,
// and `docker info` reports neither, so a Docker that cannot satisfy --gpus
// surfaces docker's start error, which gpuStartError annotates. The CDI
// mode additionally checks the daemon's CDI spec (checkCDISpec).
func checkGPUHost(g grants.Grant) error {
	v, err := readGPUDriver()
	if err != nil || v == "" {
		if _, derr := os.Stat(dxgDevice); derr != nil {
			if err == nil {
				err = errors.New("/proc/driver/nvidia/version is empty")
			}
			return fmt.Errorf("gpu is enabled but no host NVIDIA driver was found (%v; no WSL2 %s); install the NVIDIA driver, or set `gpu = false` and run `agentbox grant apply`", err, dxgDevice)
		}
	}
	if g.GPUMode() == grants.GPUCDI {
		return checkCDISpec()
	}
	return nil
}

const (
	toolkitDocURL = "https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html"
	cdiDocURL     = "https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/cdi-support.html"
)

// cdiSpecDirs and cdiDiscovered read the daemon's CDI view. known is false
// when the daemon does not report discovered devices (Docker < 28).
var cdiSpecDirs = func() ([]string, error) {
	out, err := runDocker("info", "--format", "{{json .CDISpecDirs}}")
	if err != nil {
		return nil, err
	}
	var dirs []string
	if err := json.Unmarshal(bytes.TrimSpace(out), &dirs); err != nil {
		return nil, fmt.Errorf("parse CDISpecDirs: %w", err)
	}
	return dirs, nil
}

var cdiDiscovered = func() (ids []string, known bool) {
	out, err := runDocker("info", "--format", "{{json .DiscoveredDevices}}")
	if err != nil {
		return nil, false
	}
	var devs []struct{ Source, ID string }
	if json.Unmarshal(bytes.TrimSpace(out), &devs) != nil {
		return nil, false
	}
	for _, d := range devs {
		if d.Source == "cdi" {
			ids = append(ids, d.ID)
		}
	}
	return ids, true
}

// nvidiaCDISpecs returns the contents of readable spec files for the
// nvidia.com/gpu kind. Like CDI it reads only the top level of each dir.
func nvidiaCDISpecs(dirs []string) map[string]string {
	specs := map[string]string{}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			switch filepath.Ext(e.Name()) {
			case ".json", ".yaml", ".yml":
			default:
				continue
			}
			p := filepath.Join(dir, e.Name())
			if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() || fi.Size() > 16<<20 {
				continue
			}
			b, err := os.ReadFile(p)
			if err == nil && bytes.Contains(b, []byte("nvidia.com/gpu")) {
				specs[p] = string(b)
			}
		}
	}
	return specs
}

var driverVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)*$`)

// gpuDriverVersion extracts e.g. 550.54.15 from the NVRM version line.
func gpuDriverVersion() string {
	v, err := readGPUDriver()
	if err != nil {
		return ""
	}
	for _, f := range strings.Fields(v) {
		if driverVersionPattern.MatchString(f) {
			return f
		}
	}
	return ""
}

// cdiOutputDir picks the daemon CDI directory the hint suggests: one under
// HOME survives reboots and needs no root, then /run/user, then the first.
func cdiOutputDir(dirs []string) string {
	home, _ := os.UserHomeDir()
	for _, prefix := range []string{home + string(filepath.Separator), "/run/user/"} {
		if prefix == string(filepath.Separator) {
			continue
		}
		for _, d := range dirs {
			if strings.HasPrefix(d, prefix) {
				return d
			}
		}
	}
	if len(dirs) > 0 {
		return dirs[0]
	}
	return "/etc/cdi"
}

func cdiGenerateHint(dirs []string) string {
	return fmt.Sprintf("generate it with `nvidia-ctk cdi generate --nvidia-cdi-hook-path \"$(command -v nvidia-ctk)\" --output %s/nvidia.yaml` (nvidia-ctk may be the standalone binary from NVIDIA's package; keep it at that path, containers run it as a hook on start; re-run after every driver upgrade; see %s)", cdiOutputDir(dirs), cdiDocURL)
}

// checkCDISpec verifies that the daemon has CDI enabled, can resolve
// nvidia.com/gpu=all, and that a readable NVIDIA spec matches the host
// driver version. It reads files and docker info only.
func checkCDISpec() error {
	dirs, err := cdiSpecDirs()
	if err != nil {
		return fmt.Errorf(`[gpu] inject = "cdi": cannot read the Docker CDI configuration: %v`, err)
	}
	if len(dirs) == 0 {
		return errors.New(`[gpu] inject = "cdi" but the Docker daemon has CDI disabled (docker info lists no CDI spec directories; CDI needs Docker 25+ and is enabled by default since 28); enable CDI or remove [gpu] inject from config.toml to use NVIDIA Container Toolkit`)
	}
	specs := nvidiaCDISpecs(dirs)
	ids, known := cdiDiscovered()
	if known && !slices.Contains(ids, cdiDevice) || !known && len(specs) == 0 {
		return fmt.Errorf(`[gpu] inject = "cdi" but the Docker daemon has no CDI device %s (spec directories: %s); %s`, cdiDevice, strings.Join(dirs, ", "), cdiGenerateHint(dirs))
	}
	if v := gpuDriverVersion(); v != "" && len(specs) > 0 {
		for _, spec := range specs {
			if strings.Contains(spec, v) {
				return nil
			}
		}
		paths := make([]string, 0, len(specs))
		for p := range specs {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		return fmt.Errorf(`[gpu] inject = "cdi" but the NVIDIA CDI spec (%s) does not match host driver %s; regenerate it: %s`, strings.Join(paths, ", "), v, cdiGenerateHint(dirs))
	}
	return nil
}

// toolkitHooks are the binaries whose presence in dockerd's PATH makes
// --gpus work; the host PATH is only an approximation of dockerd's.
var toolkitHooks = []string{"nvidia-container-runtime-hook", "nvidia-cdi-hook"}

var lookToolkit = func() bool {
	for _, name := range toolkitHooks {
		if _, err := exec.LookPath(name); err == nil {
			return true
		}
		for _, dir := range []string{"/usr/bin", "/usr/local/bin"} {
			if fi, err := os.Stat(filepath.Join(dir, name)); err == nil && fi.Mode().IsRegular() {
				return true
			}
		}
	}
	return false
}

// ToolkitWarning is a doctor hint for gpu = true when no Toolkit hook is
// visible on the host. It never blocks: dockerd's PATH may differ.
func ToolkitWarning() string {
	if lookToolkit() {
		return ""
	}
	msg := fmt.Sprintf("gpu = true but NVIDIA Container Toolkit (%s) was not found; docker --gpus will fail to start the container: install and configure it (%s), or set [gpu] inject = \"cdi\" in config.toml", strings.Join(toolkitHooks, " / "), toolkitDocURL)
	if ids, known := cdiDiscovered(); known && slices.Contains(ids, cdiDevice) {
		return msg + " (the daemon already resolves " + cdiDevice + ")"
	}
	return msg + " with a CDI spec generated by nvidia-ctk, no root install needed (" + cdiDocURL + ")"
}

// gpuStartError adds the next step to docker's start failure for GPU containers.
func gpuStartError(c Info, err error) error {
	if err == nil {
		return nil
	}
	switch c.GPUState() {
	case GPUAll:
		if strings.Contains(err.Error(), "could not select device driver") {
			return fmt.Errorf("%w; NVIDIA Container Toolkit is not available to this Docker daemon: install and configure it (%s), or set [gpu] inject = \"cdi\" in config.toml and generate a CDI spec with nvidia-ctk (no root install needed; %s), or set gpu = false; then run `agentbox grant apply`", err, toolkitDocURL, cdiDocURL)
		}
	case GPUCDI:
		if cerr := checkCDISpec(); cerr != nil {
			return fmt.Errorf("%w; %v", err, cerr)
		}
	}
	return err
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

func gpuGrantValue(g grants.Grant) string {
	if g.GPU {
		return "true (inject " + g.GPUMode() + ")"
	}
	return "false"
}

// GPUHostWarnings are read-only doctor checks of the host side of a GPU
// grant: the Toolkit hook or the CDI spec, per config.toml [gpu] inject.
func GPUHostWarnings(g grants.Grant) []string {
	switch g.GPUMode() {
	case grants.GPUToolkit:
		if w := ToolkitWarning(); w != "" {
			return []string{w}
		}
	case grants.GPUCDI:
		if err := checkCDISpec(); err != nil {
			return []string{err.Error()}
		}
	}
	return nil
}
