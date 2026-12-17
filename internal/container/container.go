// Package container wraps the `docker` CLI: label-based discovery,
// create/start/stop/rm, and provisioning. See
// docs/design/workspace.md §4; docs/design/container.md §2; docs/design/container.md §5; docs/design/workspace.md §6.
//
// Docker output is always parsed as JSON, never human-readable formats.
// Labels are the authoritative metadata; no local duplicate container
// state is kept.
package container

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/agybridge"
	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/linkagent"
	"github.com/KeithCoreDumped/agentbox/internal/metadata"
	"github.com/KeithCoreDumped/agentbox/internal/mountspec"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Labels applied at docker create; agentbox.workspace-id is the discovery
// key (docs/design/workspace.md §4). Schema 2 is generation-aware; schema 1 without a
// generation label is old format and is refused.
const (
	LabelManaged      = "agentbox.managed"
	LabelSchema       = "agentbox.schema"
	LabelWorkspace    = "agentbox.workspace"
	LabelWorkspaceID  = "agentbox.workspace-id"
	LabelProject      = "agentbox.project"
	LabelProfile      = "agentbox.profile"
	LabelImage        = "agentbox.image"
	LabelImageDigest  = "agentbox.image-digest"
	LabelGrantsDigest = "agentbox.grants-digest"
	LabelCreatedBy    = "agentbox.created-by"
	LabelHomeLayout   = homes.LabelHomeLayout
	LabelHomeVolume   = homes.LabelHomeVolume
	LabelHomeID       = homes.LabelHomeID
	LabelGeneration   = "agentbox.generation"
	LabelEpoch        = "agentbox.compat-epoch"
	LabelRevision     = "agentbox.revision"
	LabelSnapshot     = "agentbox.snapshot-image"
	// LabelRunSerial is the internal serial of the container's run
	// directory StateDir()/run/<id12>/<serial>. Containers without it use
	// the legacy run/<container name> layout and are migrated by upgrade.
	LabelRunSerial = "agentbox.run-serial"
	// LabelRunLayout records how the run directory is mounted. RunLayoutSplit
	// mounts only its rw/ and ro/ parts (paths.GuestRunDir); containers
	// without the label mount the whole run directory at /run/agentbox and
	// are migrated by upgrade.
	LabelRunLayout = "agentbox.run-layout"
	RunLayoutSplit = "2"

	SchemaV2 = "2"
)

// dockerBin names the docker CLI; tests point it at a stub.
var dockerBin = "docker"

var dockerRootless = func() (bool, error) { return platform.DockerRootless(dockerBin) }

var containerUser = func() (string, error) { return platform.ContainerUserForDocker(dockerBin) }

// ErrDockerNotFound marks a missing docker CLI (as opposed to a daemon
// or command failure). Callers may treat it as "agentbox is inert" —
// without docker no managed path can ever run.
var ErrDockerNotFound = errors.New("docker CLI not found in PATH")

// ErrActiveMissing marks environment state whose active container no
// longer exists in Docker. Daemon failures and identity mismatches are
// reported as other errors.
var ErrActiveMissing = errors.New("active container is missing")

// ActiveMissingError is ErrActiveMissing with the user-facing
// recovery command.
type ActiveMissingError struct{ Name string }

func (e *ActiveMissingError) Error() string {
	name := e.Name
	if name == "" {
		name = "of this workspace"
	}
	return "container " + name + " was removed outside Agentbox; its writable-layer changes are lost.\nRun `agentbox reset` to create a new container."
}

func (e *ActiveMissingError) Unwrap() error { return ErrActiveMissing }

// BlockedError is an existing container that sessions must not use until
// the command its message names runs (a blocking Assessment finding:
// incompatible helper, invalid HOME layout, unreadable state, ...).
type BlockedError struct{ Message string }

func (e *BlockedError) Error() string { return e.Message }

func activeName(st *envstate.File) string {
	if g, ok := st.Active(); ok && g.Name != "" {
		return g.Name
	}
	return ShortImageID(st.ContainerID)
}

func noSuchContainer(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such object") || strings.Contains(msg, "no such container")
}

// Info is one agentbox container discovered via docker inspect.
type Info struct {
	ShmSize *int64
	IpcMode string
	// UVCacheMountValid records Docker's readonly parent/rslave/writable-child contract.
	UVCacheMountValid bool
	StartedAt         string
	Created           string
	// Networks maps each attached network to its ID; nil when unknown.
	Networks map[string]string
	// MACs maps each attached network to the endpoint MAC address Docker
	// reports ("" for a stopped container that has run before).
	MACs           map[string]string
	ID             string
	ImageID        string
	Name           string
	Image          string
	State          string // created | running | exited | ...
	Hostname       string
	User           *string
	Init           *bool
	CapDrop        *[]string
	Env            []string
	DeviceRequests *[]DeviceRequest
	Devices        *[]inspectDevice
	GroupAdd       []string
	Labels         map[string]string
	HostMounts     []homes.Mount
	live           []LiveMount
}

// WorkspaceID returns the container's discovery key ("" for foreign
// containers, which List filters out anyway).
func (i Info) WorkspaceID() string { return i.Labels[LabelWorkspaceID] }

// Workspace returns the canonical workspace path recorded at create time.
func (i Info) Workspace() string { return i.Labels[LabelWorkspace] }

// Profile returns the profile recorded at create time.
func (i Info) Profile() string { return i.Labels[LabelProfile] }

// Running reports whether the container is in the running state.
func (i Info) Running() bool { return i.State == "running" }

// GrantsDigest is the grant snapshot recorded at create. A missing
// label is the empty-grant digest so pre-grant containers do not go
// stale on upgrade (docs/design/grants.md §5).
func (i Info) GrantsDigest() string {
	if d, ok := i.Labels[LabelGrantsDigest]; ok {
		return d
	}
	return grants.EmptyDigest()
}

// HomeLayout is the HOME volume layout recorded at create. Empty means
// the pre-isolation shared profile volume.
func (i Info) HomeLayout() string { return i.Labels[LabelHomeLayout] }

// HomeVolume is the named volume mounted as HOME.
func (i Info) HomeVolume() string { return i.Labels[LabelHomeVolume] }

// HomeID is the workspace ID whose volume subdirectory is mounted.
func (i Info) HomeID() string { return i.Labels[LabelHomeID] }

// Generation is the retained generation ID, 0 if unlabeled (old format).
func (i Info) Generation() int {
	n, _ := strconv.Atoi(i.Labels[LabelGeneration])
	return n
}

// Version is the applied environment version from labels.
func (i Info) Version() envver.Version {
	var v envver.Version
	fmt.Sscanf(i.Labels[LabelEpoch], "%d", &v.Epoch)
	fmt.Sscanf(i.Labels[LabelRevision], "%d", &v.Revision)
	return v
}

// SnapshotImage is the docker commit image this generation was created from.
func (i Info) SnapshotImage() string { return i.Labels[LabelSnapshot] }

// Schema is the agentbox.schema label.
func (i Info) Schema() string { return i.Labels[LabelSchema] }

// OldFormat reports a container this version will not take over.
func (i Info) OldFormat() bool {
	return i.Schema() != SchemaV2 || i.Labels[LabelGeneration] == ""
}

// SameID reports whether id matches this container (full or prefix).
func (i Info) SameID(id string) bool {
	if id == "" {
		return false
	}
	return i.ID == id || strings.HasPrefix(i.ID, id) || strings.HasPrefix(id, i.ID)
}

// RunDir is the container's host run directory (paths.WorkspaceRunDir).
// It is derived from labels, never from the container name, so a rename
// during replacement does not move it. Host-only files (reaper control,
// proxy registrations, caches) live in it; RunRW and RunRO locate the parts
// the container sees.
func (i Info) RunDir() string {
	if n, err := strconv.Atoi(i.Labels[LabelRunSerial]); err == nil && n > 0 && len(i.WorkspaceID()) >= 12 {
		return paths.WorkspaceRunDir(i.WorkspaceID()[:12], n)
	}
	return paths.RunDir(i.Name)
}

// SplitRun reports a container whose run directory uses RunLayoutSplit:
// its root is not visible inside the container.
func (i Info) SplitRun() bool { return i.Labels[LabelRunLayout] == RunLayoutSplit }

// RunRW is the host directory the container sees read-write at
// paths.GuestRunDir: exec/, files/ and the uv link socket.
func (i Info) RunRW() string { return runRW(i.RunDir(), i.SplitRun()) }

// RunRO is the host directory holding what the container only reads:
// tools/, config/, tools.json and container.json. Layout 2 mounts it at
// paths.GuestRODir; older containers see it at paths.GuestRunDir.
func (i Info) RunRO() string { return runRO(i.RunDir(), i.SplitRun()) }

func runRW(dir string, split bool) string {
	if split {
		return paths.RunRWDir(dir)
	}
	return dir
}

func runRO(dir string, split bool) string {
	if split {
		return paths.RunRODir(dir)
	}
	return dir
}

// LegacyLayout reports a container with the legacy layout
// (generation-suffixed name, run directory
// keyed by container name). `agentbox upgrade` migrates it.
func (i Info) LegacyLayout() bool { return i.Labels[LabelRunSerial] == "" }

// LiveMounts are the container's actual mounts from docker inspect.
func (i Info) LiveMounts() []LiveMount { return i.live }

// OldFormatError is leftover state this version refuses to take over.
type OldFormatError struct {
	WorkspaceID string
	Name        string
	Err         error
}

func (e *OldFormatError) Error() string {
	msg := "old Agentbox container state is not supported; remove the old installation and install this version cleanly (see https://github.com/KeithCoreDumped/agentbox/blob/main/docs/user/migration/fresh-install.md)"
	if e.Name != "" {
		msg += "; leftover container " + e.Name
	}
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *OldFormatError) Unwrap() error { return e.Err }

// Find returns the active container for workspaceID from the environment
// state file. Labels are used to verify identity; the first docker-ps
// match is never used as the active pointer. Old-format leftovers are
// refused rather than taken over.
func Find(workspaceID string) (*Info, error) {
	infos, err := ListWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}
	st, err := envstate.Load(workspaceID)
	if err != nil {
		var old *envstate.OldFormatError
		if errors.As(err, &old) {
			return nil, &OldFormatError{WorkspaceID: workspaceID, Err: old}
		}
		return nil, err
	}
	if err := rejectOldFormat(workspaceID, infos); err != nil {
		return nil, err
	}
	if st == nil || st.ContainerID == "" || st.ActiveGeneration == 0 {
		return nil, nil
	}
	var found *Info
	for i := range infos {
		if infos[i].SameID(st.ContainerID) {
			c := infos[i]
			found = &c
			break
		}
	}
	if found == nil {
		got, err := inspect([]string{st.ContainerID})
		if err != nil && !noSuchContainer(err) {
			return nil, fmt.Errorf("inspect active container %s: %w", ShortImageID(st.ContainerID), err)
		}
		if len(got) == 0 {
			return nil, &ActiveMissingError{Name: activeName(st)}
		}
		found = &got[0]
	}
	if found.WorkspaceID() != workspaceID || found.Generation() != st.ActiveGeneration {
		return nil, fmt.Errorf("container %s does not match the workspace state; it was not replaced automatically", found.Name)
	}
	return found, nil
}

// ListWorkspace returns every managed container for workspaceID.
func ListWorkspace(workspaceID string) ([]Info, error) {
	return discover("label=" + LabelWorkspaceID + "=" + workspaceID)
}

func rejectOldFormat(workspaceID string, infos []Info) error {
	for _, c := range infos {
		if c.OldFormat() {
			return &OldFormatError{WorkspaceID: workspaceID, Name: c.Name}
		}
	}
	return nil
}

// List returns every container labelled agentbox.managed=true, including
// ones whose workspace is no longer managed or whose path no longer
// exists (docs/design/container.md §6, docs/design/host-state-and-logging.md §2).
func List() ([]Info, error) {
	return discover("label=" + LabelManaged + "=true")
}

// discover resolves `docker ps -aq --filter ...` to IDs, then inspects
// them. Labels cannot be taken from `docker ps --format '{{json .}}'`:
// there they arrive as a comma-joined string in which a comma inside a
// label value (a legal path like /Users/.../a,b) is unrecoverable.
// `docker inspect` reports Config.Labels as a real JSON map.
func discover(filters ...string) ([]Info, error) {
	if isolatedDiscovery {
		filters = append(filters, "label="+LabelHomeVolume+"="+homes.VolumeName)
	}
	ids, err := psIDs(filters...)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	return inspect(ids)
}

func psIDs(filters ...string) ([]string, error) {
	args := []string{"ps", "-aq"}
	for _, f := range filters {
		args = append(args, "--filter", f)
	}
	out, err := runDocker(args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			ids = append(ids, line)
		}
	}
	return ids, nil
}

// inspectContainer mirrors the fields agentbox needs from
// `docker inspect` output.
type inspectContainer struct {
	ID      string `json:"Id"`
	ImageID string `json:"Image"`
	Created string `json:"Created"`
	Name    string `json:"Name"` // docker reports names with a leading "/"
	State   struct {
		Status    string `json:"Status"`
		StartedAt string `json:"StartedAt"`
	} `json:"State"`
	Config struct {
		Image    string            `json:"Image"`
		Hostname string            `json:"Hostname"`
		Labels   map[string]string `json:"Labels"`
		Env      []string          `json:"Env"`
		User     *string           `json:"User"`
	} `json:"Config"`
	HostConfig      *inspectHostConfig `json:"HostConfig"`
	Mounts          []inspectLiveMount `json:"Mounts"`
	NetworkSettings struct {
		Networks map[string]struct{ NetworkID, MacAddress string }
	}
}

type inspectHostConfig struct {
	ShmSize        int64
	IpcMode        string
	DeviceRequests []DeviceRequest  `json:"DeviceRequests"`
	Init           *bool            `json:"Init"`
	CapDrop        json.RawMessage  `json:"CapDrop"`
	Devices        *[]inspectDevice `json:"Devices"`
	GroupAdd       []string         `json:"GroupAdd"`
	Mounts         []inspectMount   `json:"Mounts"`
	Binds          []string         `json:"Binds"`
}

type inspectDevice struct {
	PathOnHost        string
	PathInContainer   string
	CgroupPermissions string
}

type inspectLiveMount struct {
	Type        string `json:"Type"`
	Name        string `json:"Name"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	Mode        string `json:"Mode"`
	RW          *bool  `json:"RW"`
}

type inspectMount struct {
	BindOptions *struct {
		Propagation          string
		ReadOnlyNonRecursive bool
	} `json:"BindOptions"`
	Type          string `json:"Type"`
	Source        string `json:"Source"`
	Target        string `json:"Target"`
	ReadOnly      bool   `json:"ReadOnly"`
	VolumeOptions *struct {
		NoCopy  bool   `json:"NoCopy"`
		Subpath string `json:"Subpath"`
	} `json:"VolumeOptions"`
}

// inspect only exposes the selected acceptance volume in an e2e build,
// including direct state-ID and replacement recovery lookups.
func inspect(ids []string) ([]Info, error) {
	infos, err := inspectUnscoped(ids)
	if err != nil || !isolatedDiscovery {
		return infos, err
	}
	visible := infos[:0]
	for _, c := range infos {
		if c.HomeVolume() == homes.VolumeName {
			visible = append(visible, c)
		}
	}
	return visible, nil
}

// inspectUnscoped is reserved for HOME mount reference checks: even an
// unlabelled external container must prevent deleting a HOME it mounts.
func inspectUnscoped(ids []string) ([]Info, error) {
	out, err := runDocker(append([]string{"inspect"}, ids...)...)
	if err != nil {
		return nil, err
	}
	return decodeContainerInspect(out)
}
func decodeContainerInspect(out []byte) ([]Info, error) {
	var raw []inspectContainer
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("parsing docker inspect output: %w", err)
	}
	infos := make([]Info, 0, len(raw))
	for _, c := range raw {
		labels := c.Config.Labels
		if labels == nil {
			labels = map[string]string{}
		}
		var shm *int64
		var requests *[]DeviceRequest
		if c.HostConfig != nil {
			shm = &c.HostConfig.ShmSize
			requests = &c.HostConfig.DeviceRequests
		} else {
			c.HostConfig = &inspectHostConfig{}
		}
		// Docker always reports Networks ({} when disconnected); nil means
		// the inspect output did not say, and network checks are skipped.
		var networks, macs map[string]string
		if c.NetworkSettings.Networks != nil {
			networks, macs = map[string]string{}, map[string]string{}
		}
		for name, n := range c.NetworkSettings.Networks {
			networks[name] = n.NetworkID
			macs[name] = strings.ToLower(n.MacAddress)
		}
		var capDrop *[]string
		if len(c.HostConfig.CapDrop) != 0 {
			capDrop = new([]string)
			if err := json.Unmarshal(c.HostConfig.CapDrop, capDrop); err != nil {
				return nil, fmt.Errorf("reading Docker CapDrop: %w", err)
			}
		}
		infos = append(infos, Info{
			ShmSize: shm, IpcMode: c.HostConfig.IpcMode, DeviceRequests: requests, StartedAt: c.State.StartedAt, Created: c.Created, Networks: networks, MACs: macs,
			ID:       c.ID,
			ImageID:  c.ImageID,
			Name:     strings.TrimPrefix(c.Name, "/"),
			Image:    c.Config.Image,
			State:    c.State.Status,
			Hostname: c.Config.Hostname,
			User:     c.Config.User, Init: c.HostConfig.Init, CapDrop: capDrop, Env: c.Config.Env, Devices: c.HostConfig.Devices, GroupAdd: c.HostConfig.GroupAdd,
			Labels:            labels,
			UVCacheMountValid: validUVBind(c.HostConfig.Mounts),
			HostMounts:        hostMounts(c.HostConfig.Mounts, c.HostConfig.Binds),
			live:              liveMounts(c.Mounts, c.HostConfig.Mounts),
		})
	}
	return infos, nil
}

func hostMounts(raw []inspectMount, binds []string) []homes.Mount {
	out := make([]homes.Mount, 0, len(raw)+len(binds))
	for _, m := range raw {
		hm := homes.Mount{Type: m.Type, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly}
		if m.VolumeOptions != nil {
			hm.Subpath = m.VolumeOptions.Subpath
			hm.NoCopy = m.VolumeOptions.NoCopy
		}
		out = append(out, hm)
	}
	for _, bind := range binds {
		parts := strings.Split(bind, ":")
		if len(parts) < 2 {
			continue
		}
		ro := len(parts) > 2 && strings.Contains(parts[2], "ro")
		out = append(out, homes.Mount{Type: "bind", Source: parts[0], Target: parts[1], ReadOnly: ro})
	}
	return out
}

// deviceGroups lists the supplementary groups granted devices need. The
// host user's primary GID is already the container user's group.
func deviceGroups(devs []grants.Device) []int {
	primaryGID := os.Getgid()
	seen := map[int]bool{}
	var out []int
	for _, d := range devs {
		if d.GID <= 0 || d.GID == primaryGID || seen[d.GID] {
			continue
		}
		seen[d.GID] = true
		out = append(out, d.GID)
	}
	return out
}

// liveMode reduces Docker's Mode (which may carry SELinux or
// propagation options such as "z" or "ro,z") to ro/rw, preferring RW.
func liveMode(m inspectLiveMount) string {
	if m.RW != nil {
		if *m.RW {
			return "rw"
		}
		return "ro"
	}
	for _, opt := range strings.Split(m.Mode, ",") {
		if opt == "ro" {
			return "ro"
		}
	}
	return "rw"
}

func liveMounts(live []inspectLiveMount, host []inspectMount) []LiveMount {
	if len(live) > 0 {
		out := make([]LiveMount, 0, len(live))
		for _, m := range live {
			source := m.Source
			if m.Type == "volume" {
				// Docker's live Source is a daemon filesystem path; compare
				// volume identity using Name, as in the create options.
				if m.Name != "" {
					source = m.Name
				} else {
					for _, configured := range host {
						if configured.Type == "volume" && configured.Target == m.Destination {
							source = configured.Source
							break
						}
					}
				}
			}
			out = append(out, LiveMount{Type: m.Type, Source: source, Destination: m.Destination, Mode: liveMode(m)})
		}
		return out
	}
	out := make([]LiveMount, 0, len(host))
	for _, m := range host {
		out = append(out, LiveMount{Type: m.Type, Source: m.Source, Destination: m.Target, Mode: func() string {
			if m.ReadOnly {
				return "ro"
			}
			return "rw"
		}()})
	}
	return out
}

func runDocker(args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(dockerBin, args...)
	if len(args) > 0 && args[0] == "create" {
		cmd.Env = withoutClearedEnv(os.Environ())
	}
	if len(args) > 0 && args[0] == "commit" {
		// Let dockerd finish committing before restoring the source
		// after a terminal interrupt.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, dockerError(err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// fullHexID matches a 64-hex workspace, container or image ID.
var fullHexID = regexp.MustCompile(`[0-9a-f]{64}`)

// dockerError normalizes docker CLI failures: a missing binary is
// ErrDockerNotFound; a non-zero exit carries stderr's first lines.
// Full IDs in stderr, such as homes/<id> paths printed by the HOME
// helpers, are cut to the 12-char display form.
func dockerError(err error, stderr string) error {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return ErrDockerNotFound
	}
	if msg := strings.TrimSpace(stderr); msg != "" {
		return fmt.Errorf("docker: %s", fullHexID.ReplaceAllStringFunc(msg, homes.ShortID))
	}
	return fmt.Errorf("docker: %w", err)
}

// Ensure returns the running active container for (root, profile),
// creating generation 1 as needed (docs/design/container.md §5). It takes the shared
// maintain lock for the call; session callers that already hold that
// lock should use EnsureHeld so the lock spans docker exec.
//
// The provisioning flock serializes find/create/start only. created
// reports whether docker create ran. progress receives image-pull
// output. Every path that ends with a running container also starts
// the per-container reaper (docs/design/session-execution.md §4).
func Ensure(root, profile, imageTag string, progress io.Writer) (*Info, bool, error) {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id := workspace.ID(root, profile)
	unlock, err := LockSession(id)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	return EnsureHeld(root, profile, imageTag, progress)
}

// EnsureHeld is Ensure without taking the session lock. The caller must
// already hold the shared maintain lock.
func EnsureHeld(root, profile, imageTag string, progress io.Writer) (*Info, bool, error) {
	return EnsureHeldRegister(root, profile, imageTag, progress, nil)
}

// EnsureHeldRegister registers a session while still holding the provisioning
// lock. Driver recovery cannot stop a container between ensure and registration.
func EnsureHeldRegister(root, profile, imageTag string, progress io.Writer, register func(*Info) error, input ...*hostinput.Reader) (*Info, bool, error) {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id := workspace.ID(root, profile)
	if err := prepareBeforeStart(id, imageTag); err != nil {
		return nil, false, err
	}
	unlock, err := lockProvision(id)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	c, created, err := ensureLocked(root, profile, id, imageTag, progress, input...)
	if err == nil && register != nil {
		err = register(c)
	}
	return c, created, err
}

// prepareBeforeStart prepares tools outside the provisioning lock when the
// locked step will start or create the container; that step then refreshes
// offline. The container state may change before the lock is taken, which
// only means the preparation was unnecessary or the start finds no download.
func prepareBeforeStart(id, imageTag string) error {
	c, err := Find(id)
	if err != nil || (c != nil && c.Running()) {
		return nil
	}
	return prepareStartTools(c, imageTag)
}

func ensureLocked(root, profile, id, imageTag string, progress io.Writer, input ...*hostinput.Reader) (*Info, bool, error) {
	st, err := envstate.Load(id)
	if err != nil {
		var old *envstate.OldFormatError
		if errors.As(err, &old) {
			return nil, false, &OldFormatError{WorkspaceID: id, Err: old}
		}
		return nil, false, err
	}
	if st != nil && st.BlocksSessions() {
		return nil, false, pendingOperationError(st)
	}
	c, err := Find(id)
	if err != nil {
		return nil, false, err
	}
	if c != nil {
		if _, err := CheckWorkspaceGrant(root, profile, c); err != nil {
			return nil, false, err
		}
		assessment := EvaluateExisting(root, profile, imageTag, c, st)
		if assessment.Blocked {
			return nil, false, &BlockedError{Message: assessment.Messages()}
		}
		if assessment.Pending() {
			fmt.Fprintln(progress, "agentbox: "+assessment.UpgradeHint())
		}
		if err := checkExistingHome(*c, id); err != nil {
			return nil, false, err
		}

		if c.Running() {
			if err := recoverGPUDriver(c, progress); err != nil {
				return nil, false, err
			}
			if err := startContainer(*c, progress, input...); err != nil {
				return nil, false, err
			}
			startReaper(*c, progress)
			return c, false, nil
		}
		ver := AppliedVersion(id, *c)
		source := metadataSource(ver, c.SnapshotImage())
		image := imageTag
		if st != nil {
			if st.BaseImage != "" {
				image = st.BaseImage
			}
			if g, ok := st.Active(); ok && g.SnapshotSource != "" {
				source = g.SnapshotSource
			}
		}
		if err := writeRunMetadata(c.RunDir(), c.SplitRun(), root, profile, id, image, c.Generation(), ver, source); err != nil {
			return nil, false, err
		}
		fmt.Fprintf(progress, "agentbox: starting container %s\n", c.Name)
		if err := startContainer(*c, progress, input...); err != nil {
			return nil, false, err
		}
		c.State = "running"
		installWSLRegStub(*c, progress)
		refreshProxyInfo(c)
		cleanupEphemeralCredentials(*c)
		startReaper(*c, progress)
		return c, false, nil
	}

	return createWithProgress(root, profile, id, imageTag, st, progress, input...)
}

// createWithProgress creates the first container and reports each step
// on progress (stderr; stdout belongs to the CLI).
func createWithProgress(root, profile, id, imageTag string, st *envstate.File, progress io.Writer, input ...*hostinput.Reader) (*Info, bool, error) {
	started := time.Now()
	g, err := prepareCreate(root, profile, imageTag, progress)
	if err != nil {
		return nil, false, err
	}
	fmt.Fprintf(progress, "agentbox: creating container %s for %s\n", workspace.ContainerName(root, profile), root)
	fmt.Fprintf(progress, "agentbox: applying grant %s\n", grantLine(root, profile, g))
	c, created, err := createFirst(root, profile, id, imageTag, g, st, progress, input...)
	if err == nil {
		fmt.Fprintf(progress, "agentbox: container ready (%s)\n", time.Since(started).Round(time.Second))
	}
	return c, created, err
}

// grantLine summarizes the grant applied at create.
func grantLine(root, profile string, g grants.Grant) string {
	file := filepath.Base(grants.FilePath(root, profile))
	if _, err := os.Stat(grants.FilePath(root, profile)); err != nil {
		file = "(none)"
	}
	parts := []string{plural(len(g.Mounts), "mount", "mounts")}
	if len(g.Devices) > 0 {
		parts = append(parts, plural(len(g.Devices), "device", "devices"))
	}
	parts = append(parts, "gpu "+ExpectedGPU(g))
	return file + ": " + strings.Join(parts, ", ")
}

// prepareCreate loads the grant and makes sure the image is present —
// everything create needs that can fail before docker is touched.
// Grants are read only when creating; an existing container is reused
// even if the grant file is now invalid (docs/design/grants.md §5).
func prepareCreate(root, profile, imageTag string, progress io.Writer) (grants.Grant, error) {
	if err := checkWorkspaceDaemon(root, profile); err != nil {
		return grants.Grant{}, err
	}
	current, _ := Find(workspace.ID(root, profile))
	g, err := CheckWorkspaceGrant(root, profile, current)
	if err != nil {
		return grants.Grant{}, err
	}
	if err := ensureImage(imageTag, progress); err != nil {
		return grants.Grant{}, err
	}
	if err := RequireLocalImage(imageTag); err != nil {
		return grants.Grant{}, err
	}
	return g, nil
}

// CheckWorkspaceGrant loads the workspace grant as create does and checks
// the host configuration it requires, so maintenance fails before it
// records an operation or allocates a generation. c supplies the recorded
// conda prefix; nil detects it on the host.
func CheckWorkspaceGrant(root, profile string, c *Info) (grants.Grant, error) {
	g, err := grants.LoadWithConda(root, profile, recordedCondaPrefix(c))
	if err != nil {
		return grants.Grant{}, fmt.Errorf("workspace grant: %w", err)
	}
	if err := CheckGrantRequirements(g); err != nil {
		return grants.Grant{}, fmt.Errorf("workspace grant: %w", err)
	}
	return g, nil
}

type createOpts struct {
	input          *hostinput.Reader
	ProxyTopology  string
	Name           string
	Hostname       string
	Root           string
	Profile        string
	ID             string
	ImageTag       string
	Digest         string
	RunDir         string
	User           string
	Home           string
	Grant          grants.Grant
	Generation     int
	Version        envver.Version
	Source         string
	SnapshotID     string
	BaseImage      string
	BaseDigest     string
	HelperProtocol int
	Conda          *pkgcfg.CondaInfo
	ToolArch       string
	// CUDA is the host Toolkit resolved at create; "" mounts none.
	CUDA string
	// UVPython is the host uv python dir recorded for a uv = true generation.
	UVPython string
}

func createFirst(root, profile, id, imageTag string, g grants.Grant, st *envstate.File, progress io.Writer, input ...*hostinput.Reader) (*Info, bool, error) {
	if st == nil {
		st = &envstate.File{Generations: map[string]envstate.Generation{}}
	}
	if op, err := existingOperation(st, envstate.OpCreate); err != nil {
		return nil, false, err
	} else if op != nil {
		return resumeCreate(root, profile, id, imageTag, g, st, progress, input...)
	}
	ver := ImageVersion(imageTag)
	gen := st.AllocateGeneration()
	name := workspace.ContainerName(root, profile)
	st.Operation = &envstate.Operation{
		Kind:                envstate.OpCreate,
		TargetImage:         imageTag,
		Status:              envstate.StatusInProgress,
		Phase:               envstate.PhaseCreating,
		CandidateGeneration: gen,
		CandidateName:       name,
		TargetEpoch:         ver.Epoch,
		TargetRevision:      ver.Revision,
	}
	if err := envstate.Save(id, st); err != nil {
		return nil, false, err
	}
	return resumeCreate(root, profile, id, imageTag, g, st, progress, input...)
}

func resumeCreate(root, profile, id, imageTag string, g grants.Grant, st *envstate.File, progress io.Writer, input ...*hostinput.Reader) (*Info, bool, error) {
	op := st.Operation
	ver := ImageVersion(imageTag)
	if op.TargetEpoch != 0 || op.TargetRevision != 0 {
		ver = envver.Version{Epoch: op.TargetEpoch, Revision: op.TargetRevision}
	}
	digest := ImageDigest(imageTag)
	source := metadataSource(ver, "")
	gen := op.CandidateGeneration
	name := op.CandidateName
	if want := workspace.ContainerName(root, profile); name != want {
		// A create journal from an earlier Agentbox version names a
		// generation-suffixed container; it never became active.
		if name != "" {
			if old, err := inspectByNameOrID(name); err == nil && old != nil && old.WorkspaceID() == id && old.LegacyLayout() {
				if err := Remove(old.ID); err != nil {
					return nil, false, err
				}
			}
		}
		name = want
		op.CandidateName = name
		op.CandidateID = ""
	}
	o, err := newCreateOpts(root, profile, id, imageTag, digest, name, gen, ver, source, "", g)
	if err != nil {
		return nil, false, failMaintenance(id, st, nil, false, err)
	}
	o.input = hostinput.First(input)
	c, err := ensureCandidate(st, o, progress)
	if err != nil {
		return nil, false, failMaintenance(id, st, nil, false, err)
	}
	if err := setOpPhase(id, st, envstate.PhaseSwitching); err != nil {
		return nil, false, err
	}
	if err := commitActive(id, st, gen, c, o); err != nil {
		return nil, false, err
	}
	return c, true, nil
}

func newCreateOpts(root, profile, id, imageTag, digest, name string, gen int, ver envver.Version, source, snapshot string, g grants.Grant) (createOpts, error) {
	user, home, err := createHostUser(root)
	if err != nil {
		return createOpts{}, err
	}
	if homes.CoversCLIState(root, home) {
		return createOpts{}, fmt.Errorf("workspace %s covers CLI state under %s", root, home)
	}
	for _, m := range g.Mounts {
		if homes.CoversCLIState(m.Path, home) {
			return createOpts{}, fmt.Errorf("grant mount %s covers CLI state under %s", m.Path, home)
		}
	}
	base := imageTag
	baseDigest := digest
	if snapshot != "" {
		base = imageTag
		baseDigest = digest
	}
	return createOpts{
		Name: name, Hostname: g.EffectiveHostname(root, profile),
		Root: root, Profile: profile, ID: id,
		ImageTag: imageTag, Digest: digest, RunDir: paths.WorkspaceRunDir(id[:12], gen),
		User: user, Home: home, Grant: g, Generation: gen, Version: ver,
		Source: source, SnapshotID: snapshot, BaseImage: base, BaseDigest: baseDigest,
	}, nil
}

func createGeneration(o createOpts, progress io.Writer) (*Info, error) {
	if o.HelperProtocol == 0 {
		o.HelperProtocol, _ = ImageAuxProtocol(o.ImageTag)
	}
	if err := ensureWorkspaceHome(o.Root, o.Profile, o.ID, o.ImageTag); err != nil {
		return nil, err
	}
	metaImage := o.BaseImage
	if metaImage == "" {
		metaImage = o.ImageTag
	}
	if err := os.Remove(forwardPath(o.RunDir)); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err := writeRunMetadata(o.RunDir, true, o.Root, o.Profile, o.ID, metaImage, o.Generation, o.Version, o.Source); err != nil {
		return nil, err
	}
	if err := grants.WriteSnapshot(o.RunDir, o.Grant); err != nil {
		return nil, err
	}
	if err := createWorkspaceContainer(&o); err != nil {
		if existing, ierr := inspectByNameOrID(o.Name); ierr == nil && existing != nil && existing.Name == o.Name {
			if verr := validateCandidate(*existing, o); verr != nil {
				return nil, discardShmCandidate(*existing, verr)
			}
			return finishGeneration(o, progress)
		}
		return nil, err
	}
	return finishGeneration(o, progress)
}

// Network topology and container attachment are one transaction with respect
// to proxy maintenance. Release before finishGeneration takes the start lock.
func createWorkspaceContainer(o *createOpts) error {
	// Tools are selected for the image architecture: downloaded on macOS,
	// hardlinked from the host on Linux, where both must therefore match.
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		arch, err := imageArchitecture(o.ImageTag)
		if err != nil {
			return err
		}
		if runtime.GOOS == "linux" && arch != runtime.GOARCH {
			return fmt.Errorf("heterogeneous image arch unsupported: image is linux/%s but the host is linux/%s", arch, runtime.GOARCH)
		}
		o.ToolArch = arch
	}
	if err := tools.EnsureRoots(); err != nil {
		return err
	}
	if o.Grant.UV {
		if err := uvcache.EnsureRoot(); err != nil {
			return err
		}
	}
	if o.Grant.Conda {
		info, err := detectConda(o.Grant, o.Root, o.RunDir, o.Home)
		if err != nil {
			return err
		}
		o.Conda = info
	}
	cuda, err := cudaToolkit(o.Grant)
	if err != nil {
		return err
	}
	o.CUDA = cuda
	if err := prepareUVPython(o); err != nil {
		return err
	}
	if err := prepareHomeMountPoints(*o); err != nil {
		return err
	}
	if o.Grant.Network == "proxy" {
		unlock, err := fslock.Lock(paths.ProxyLock())
		if err != nil {
			return err
		}
		defer unlock()
		if err := prepareProxyCreate(o); err != nil {
			return err
		}
	}
	args, err := createArgs(*o)
	if err != nil {
		return err
	}
	_, err = runDocker(args...)
	return err
}

func finishGeneration(o createOpts, progress io.Writer) (*Info, error) {
	infos, err := inspect([]string{o.Name})
	if err != nil {
		return nil, err
	}
	if len(infos) == 0 {
		return nil, fmt.Errorf("container %s was created but could not be found", o.Name)
	}
	c := infos[0]
	if err := validateCandidate(c, o); err != nil {
		return nil, discardShmCandidate(c, err)
	}
	if err := startContainer(c, progress, o.input); err != nil {
		if cleanup := Remove(c.ID); cleanup != nil {
			return nil, fmt.Errorf("%w; removing failed candidate: %v", err, cleanup)
		}
		return nil, err
	}
	if err := ensureContainerUser(c.ID, progress); err != nil {
		_ = Remove(c.ID)
		return nil, err
	}
	refreshCUDALinker(c, progress)
	cleanGPUPlaceholders(c, o, progress)
	installWSLRegStub(c, progress)
	recordWriteBaseline(c)
	c.State = "running"
	refreshProxyInfo(&c)
	cleanupEphemeralCredentials(c)
	startReaper(c, progress)
	return &c, nil
}

// validateCandidate checks a container before a retry can adopt it or
// make it active. Never remove a mismatched container by name: it may
// belong to another workspace or to a user.
func validateCandidate(c Info, o createOpts) error {
	if o.Grant.UV {
		if c.Labels[uvcache.Label] != "true" || !c.UVCacheMountValid {
			return fmt.Errorf("candidate container %s missing readonly rslave uv cache mount", c.Name)
		}
	} else {
		if c.Labels[uvcache.Label] != "" {
			return fmt.Errorf("candidate has unexpected uv cache label")
		}
		for _, m := range c.HostMounts {
			if m.Target == uvcache.GuestRoot {
				return fmt.Errorf("candidate has ungranted uv cache mount")
			}
		}
	}
	if err := validUVPythonCandidate(c, &o); err != nil {
		return err
	}

	if o.Grant.Conda && o.Conda == nil {
		info, err := pkgcfg.ParseCondaLabel(c.Labels[pkgcfg.CondaLabel])
		if err != nil {
			return err
		}
		o.Conda = info
	}
	bad := func(why string) error {
		return fmt.Errorf("new container %s does not match the requested configuration: %s", c.Name, why)
	}
	if err := proxyCandidate(c, o); err != nil {
		return bad(err.Error())
	}
	if c.Name != o.Name || c.Labels[LabelManaged] != "true" || c.Schema() != SchemaV2 ||
		c.WorkspaceID() != o.ID || c.Workspace() != o.Root || c.Profile() != o.Profile || c.Generation() != o.Generation {
		return bad("identity")
	}
	image := o.BaseImage
	if image == "" {
		image = o.ImageTag
	}
	digest := o.BaseDigest
	if digest == "" {
		digest = o.Digest
	}
	createdFrom := o.ImageTag
	if o.SnapshotID != "" {
		createdFrom = o.SnapshotID
	}
	if c.Image != createdFrom || c.Labels[LabelImage] != image || c.SnapshotImage() != o.SnapshotID || c.Labels[LabelImageDigest] != digest ||
		c.Labels[LabelGrantsDigest] != grants.Digest(o.Grant) || c.Version() != o.Version {
		return bad("image, snapshot, grant, or version labels")
	}
	if c.GPUState() != ExpectedGPU(o.Grant) {
		return bad("GPU request is " + c.GPUState())
	}
	if err := homes.CheckWorkspaceMounts(c.HostMounts, o.Home, o.ID); err != nil {
		return bad("HOME mount: " + err.Error())
	}
	if !c.SplitRun() {
		return bad("run directory layout")
	}
	for _, want := range append([]homes.Mount{{Type: "bind", Source: o.Root, Target: o.Root}}, runMounts(o.RunDir)...) {
		found := false
		for _, got := range c.HostMounts {
			if got.Type == want.Type && got.Source == want.Source && got.Target == want.Target && got.ReadOnly == want.ReadOnly {
				found = true
				break
			}
		}
		if !found {
			return bad("missing bind mount " + want.Source + " -> " + want.Target)
		}
	}
	for _, want := range toolMounts(o.Home) {
		found := false
		for _, got := range c.HostMounts {
			if got.Type == want.Type && got.Source == want.Source && got.Target == want.Destination && got.ReadOnly {
				found = true
				break
			}
		}
		if !found {
			return bad("missing readonly tool/update mount " + want.Destination)
		}
	}
	for _, grant := range o.Grant.Mounts {
		found := false
		for _, got := range c.HostMounts {
			if got.Type == "bind" && got.Source == grant.Path && got.Target == grant.Path && got.ReadOnly == (grant.Mode == grants.MountModeRO) {
				found = true
				break
			}
		}
		if !found {
			return bad("missing grant mount " + grant.Path)
		}
	}
	if o.Grant.Conda {
		if o.Conda == nil {
			return bad("missing conda metadata")
		}
		for _, want := range o.Conda.Mounts {
			found := false
			for _, got := range c.HostMounts {
				if got.Type == "bind" && got.Source == want.Path && got.Target == want.Path && got.ReadOnly {
					found = true
					break
				}
			}
			if !found {
				return bad("missing readonly conda mount " + want.Path)
			}
		}
	} else if c.Labels[pkgcfg.CondaLabel] != "" {
		return bad("unexpected conda metadata")
	}
	if err := validateCUDACandidate(c, o); err != nil {
		return bad(err.Error())
	}
	for _, got := range c.HostMounts {
		if got.Type == "volume" && got.Source == homes.VolumeName && got.Target == o.Home {
			continue
		}
		if got.Type != "bind" {
			return bad("unexpected mount " + got.Target)
		}
		if got.Source == o.Root && got.Target == o.Root && !got.ReadOnly {
			continue
		}
		internalRun := false
		for _, want := range runMounts(o.RunDir) {
			if got.Source == want.Source && got.Target == want.Target && got.ReadOnly == want.ReadOnly {
				internalRun = true
			}
		}
		if internalRun {
			continue
		}
		if o.Grant.Network == "proxy" && got.Source == filepath.Join(o.RunDir, "resolv.conf") && got.Target == "/etc/resolv.conf" && got.ReadOnly {
			continue
		}
		live := LiveMount{Type: got.Type, Source: got.Source, Destination: got.Target, Mode: map[bool]string{true: "ro", false: ""}[got.ReadOnly]}
		allowed := internalToolMount(live, o.Home) || cudaMount(live, c.Labels[LabelCUDA])
		if o.Grant.UV && got.Source == o.UVPython && got.Target == o.UVPython && got.ReadOnly {
			allowed = true
		}
		if o.Conda != nil {
			for _, m := range o.Conda.Mounts {
				if got.Source == m.Path && got.Target == m.Path && got.ReadOnly {
					allowed = true
				}
			}
		}
		for _, grant := range o.Grant.Mounts {
			if got.Source == grant.Path && got.Target == grant.Path && got.ReadOnly == (grant.Mode == grants.MountModeRO) {
				allowed = true
				break
			}
		}
		if !allowed {
			return bad("unexpected mount " + got.Target)
		}
	}
	if err := validateSharedMemory(c, o.Grant); err != nil {
		return err
	}
	return nil
}

func commitActive(id string, st *envstate.File, gen int, c *Info, o createOpts) error {
	proto := o.HelperProtocol
	if proto == 0 {
		proto, _ = strconv.Atoi(c.Labels[LabelHelperProtocol])
	}
	if o.SnapshotID != "" {
		proto = st.HelperProtocol
	}
	st.HelperProtocol = proto
	st.CompatEpoch = o.Version.Epoch
	st.Revision = o.Version.Revision
	st.ContainerID = c.ID
	st.BaseImage = o.BaseImage
	if st.BaseImage == "" {
		st.BaseImage = o.ImageTag
	}
	st.BaseImageDigest = o.BaseDigest
	if st.BaseImageDigest == "" {
		st.BaseImageDigest = o.Digest
	}
	st.ActiveGeneration = gen
	if st.NextAlloc <= gen {
		st.NextAlloc = gen + 1
	}
	st.PutGeneration(gen, envstate.Generation{
		HelperProtocol:  proto,
		ContainerID:     c.ID,
		Name:            c.Name,
		RunDir:          o.RunDir,
		CompatEpoch:     o.Version.Epoch,
		Revision:        o.Version.Revision,
		BaseImageDigest: st.BaseImageDigest,
		SnapshotImageID: o.SnapshotID,
		SnapshotSource:  o.Source,
	})
	st.Operation = nil
	return envstate.Save(id, st)
}

func metadataSource(ver envver.Version, snapshot string) string {
	if snapshot != "" {
		return "snapshot"
	}
	if ver.Versioned() {
		return "ghcr"
	}
	return "local"
}

// HeldExecLocks returns exec-id lock files under the container's run
// directory that are currently held by a live session.
func HeldExecLocks(c Info) ([]string, error) {
	return heldExecLocks(c)
}

// exec/ is container-writable and read only through a handle confined to
// RunRW. An exec/ that is not a real directory holds no locks: it is
// never followed, and the next session repairs it. (The container can
// always hide a session by deleting its lock; that is not a host-side
// boundary.)
func heldExecLocks(c Info) ([]string, error) {
	held, _, err := execLocks(c, false)
	return held, err
}

// execLocks lists the held exec locks and, with content, each lock's
// recorded CLI name and modification time.
func execLocks(c Info, content bool) ([]string, map[string]execLockInfo, error) {
	rw, err := rundir.Open(c.RunRW())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer rw.Close()
	entries, err := rw.ReadDir(paths.GuestExecDirName)
	var planted *rundir.EntryError
	if errors.Is(err, fs.ErrNotExist) || errors.As(err, &planted) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var held []string
	info := map[string]execLockInfo{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".lock") {
			continue
		}
		rel := paths.GuestExecDirName + "/" + e.Name()
		busy, err := rw.Held(rel)
		if err != nil {
			return nil, nil, err
		}
		if !busy {
			continue
		}
		held = append(held, e.Name())
		if content {
			var li execLockInfo
			if fi, err := rw.Lstat(rel); err == nil {
				li.started = fi.ModTime()
			}
			if b, err := rw.ReadFile(rel, 4096); err == nil {
				li.cli = strings.TrimSpace(string(b))
			}
			info[e.Name()] = li
		}
	}
	return held, info, nil
}

type execLockInfo struct {
	cli     string
	started time.Time
}

// createArgs builds the `docker create` invocation of docs/design/container.md §2:
// --init for tini reaping, the display hostname, the full label set, fixed container env,
// workspace + run-dir bind mounts, the per-workspace HOME subpath, and
// `sleep infinity` as the long-lived main process. Snapshot labels/env
// from docker commit are overwritten by this explicit set.
func createArgs(o createOpts) ([]string, error) {
	u, err := containerUser()
	if err != nil {
		return nil, err
	}
	if err := checkRootlessNetwork(o.Grant.Network); err != nil {
		return nil, err
	}
	if o.Grant.UV {
		if err := checkUVPlatform(); err != nil {
			return nil, err
		}
	}
	project := workspace.Project(o.Root)
	rev := ""
	if o.Version.Revision > 0 {
		rev = strconv.Itoa(o.Version.Revision)
	}
	imageLabel := o.BaseImage
	if imageLabel == "" {
		imageLabel = o.ImageTag
	}
	digest := o.BaseDigest
	if digest == "" {
		digest = o.Digest
	}
	args := []string{"create", "--name", o.Name, "--init", "--cap-drop", "MKNOD"}
	if size := o.Grant.EffectiveShmSize(); size != 0 {
		args = append(args, fmt.Sprintf("--shm-size=%d", size))
	}
	if o.Grant.GPU {
		if err := checkGPUHost(o.Grant); err != nil {
			return nil, err
		}
		args = append(args, gpuCreateArgs(o.Grant)...)
	}
	if o.Grant.Network == "proxy" {
		args = append(args, "--network", proxyName, "--label", LabelNetwork+"=proxy", "--label", LabelProxyTopology+"="+o.ProxyTopology, "-v", filepath.Join(o.RunDir, "resolv.conf")+":/etc/resolv.conf:ro")
	}
	if o.Hostname != "" {
		args = append(args, "--hostname", o.Hostname)
	}
	if mac := o.Grant.MACAddress; mac != "" {
		// Applies to the only network: the default bridge, or agentbox-proxy.
		if err := checkMACConflict(o.ID, mac); err != nil {
			return nil, err
		}
		args = append(args, "--mac-address", mac)
	}
	labels := [][2]string{
		{LabelManaged, "true"},
		{pkgcfg.CondaLabel, ""},
		{uvcache.Label, ""},
		{LabelCUDA, o.CUDA},
		{uvcache.PythonLabel, ""},
		{"agentbox.tool-arch", toolArch(o.ToolArch)},
		{LabelHelperProtocol, strconv.Itoa(o.HelperProtocol)},
		{LabelSchema, SchemaV2},
		{LabelWorkspace, o.Root},
		{LabelWorkspaceID, o.ID},
		{LabelProject, project},
		{LabelProfile, o.Profile},
		{LabelImage, imageLabel},
		{LabelImageDigest, digest},
		{LabelGrantsDigest, grants.Digest(o.Grant)},
		{LabelCreatedBy, "agentbox"},
		{LabelHomeLayout, homes.LayoutVersion},
		{LabelHomeVolume, homes.VolumeName},
		{LabelHomeID, o.ID},
		{LabelGeneration, strconv.Itoa(o.Generation)},
		{LabelRunSerial, strconv.Itoa(o.Generation)},
		{LabelRunLayout, RunLayoutSplit},
		{LabelEpoch, strconv.Itoa(o.Version.Epoch)},
		{LabelRevision, rev},
	}
	if o.SnapshotID != "" {
		labels = append(labels, [2]string{LabelSnapshot, o.SnapshotID})
	}
	for _, l := range labels {
		args = append(args, "--label", l[0]+"="+l[1])
	}
	if u != "" {
		args = append(args, "--user", u)
	}
	for _, e := range [][2]string{
		{"HOME", o.Home},
		{"USER", o.User},
		{"AGENTBOX_MANAGED", "1"},
		{"AGENTBOX_WORKSPACE", o.Root},
		{"AGENTBOX_WORKSPACE_ID", o.ID},
		{"AGENTBOX_PROJECT", project},
		{"AGENTBOX_PROFILE", o.Profile},
		{"AGENTBOX_HOST_PLATFORM", runtime.GOOS},
		{"AGENTBOX_GUEST_PLATFORM", "linux"},
	} {
		args = append(args, "-e", e[0]+"="+e[1])
	}
	// --mount, unlike -v, refuses a missing bind source instead of
	// creating it as root on the host.
	args = append(args,
		"--mount", mountspec.Bind(o.Root, o.Root, false),
		"--mount", homes.CreateMountSpec(o.Home, o.ID))
	for _, m := range runMounts(o.RunDir) {
		args = append(args, "--mount", mountspec.Bind(m.Source, m.Target, m.ReadOnly))
	}
	for _, m := range o.Grant.Mounts {
		args = append(args, "--mount", mountspec.Bind(m.Path, m.Path, m.Mode == grants.MountModeRO))
	}
	args = append(args, "--mount", mountspec.Bind(paths.ToolsDir(), tools.GuestRoot, true))
	for _, sub := range homes.ToolUpdateDirs {
		args = append(args, "--mount", mountspec.Bind(paths.EmptyDir(), filepath.Join(o.Home, sub), true))
	}
	if o.Grant.UV {
		if o.UVPython == "" {
			return nil, fmt.Errorf("uv = true: host uv python dir was not resolved")
		}
		args = append(args, "--mount", uvcache.MountSpec(), "--label", uvcache.Label+"=true",
			"--mount", uvcache.PythonMountSpec(o.UVPython), "--label", uvcache.PythonLabel+"="+o.UVPython)
	}
	args = append(args, uvPythonEnvArgs(o.Grant.UV, o.UVPython, o.Home)...)
	args = append(args, "-e", "PATH="+tools.GuestBin+":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"+cudaPath(o.CUDA))
	args = append(args, cudaCreateArgs(o.CUDA)...)
	if o.Conda != nil {
		args = append(args, o.Conda.DockerArgs()...)
	} else {
		args = append(args, "--env", "CONDARC")
	}
	for _, d := range o.Grant.Devices {
		args = append(args, "--device", d.Path)
	}
	for _, gid := range deviceGroups(o.Grant.Devices) {
		args = append(args, "--group-add", strconv.Itoa(gid))
	}
	image := o.ImageTag
	if o.SnapshotID != "" {
		image = o.SnapshotID
	}
	args = append(args, image, "sleep", "infinity")
	return args, nil
}

// ensureContainerUser runs agentbox-exec --ensure-user as root so sudo
// can resolve the host uid on Linux and macOS (docs/design/container-user.md §1).
func ensureContainerUser(nameOrID string, progress io.Writer) error {
	cu, err := containerUser()
	if err != nil {
		return err
	}
	uid, gid, ok := strings.Cut(cu, ":")
	if !ok {
		return fmt.Errorf("invalid container user %q", cu)
	}
	var stderr bytes.Buffer
	cmd := exec.Command(dockerBin, "exec", "-u", "0", nameOrID, GuestExecBin, "--ensure-user", uid, gid)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ensure-user: %w", dockerError(err, stderr.String()))
	}
	return nil
}

func createHostUser(root string) (string, string, error) {
	user, home, err := platform.HostUser()
	if err != nil {
		return "", "", err
	}
	if workspace.Covers(root, home) {
		return "", "", fmt.Errorf("workspace %s covers host HOME %s", root, home)
	}
	return user, home, nil
}

// writeRunMetadata writes container.json into the host run dir that is
// bind-mounted at /run/agentbox (docs/design/container.md §2; docs/design/container.md §3). The host rewrites it
// before every create and start so it survives stop/start cycles. It
// never carries secrets or session content.
func writeRunMetadata(runDir string, split bool, root, profile, id, imageTag string, gen int, ver envver.Version, source string) error {
	if err := prepareRunDir(runDir, split); err != nil {
		return err
	}
	ro := runRO(runDir, split)
	auxfiles.DropCachedProtocol(runDir)
	meta := metadata.Container{
		SchemaVersion: 1,
		Managed:       true,
		Workspace:     root,
		WorkspaceID:   id,
		Project:       workspace.Project(root),
		Profile:       profile,
		Image:         imageTag,
		HostPlatform:  runtime.GOOS,
		GuestPlatform: "linux",
		Sudo:          true,
		CompatEpoch:   ver.Epoch,
		Revision:      ver.Revision,
		Generation:    gen,
		Environment:   ver.String(),
		Source:        source,
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	// Replace by rename: the container sees ro/ through a directory mount.
	return atomicfile.Write(filepath.Join(ro, paths.ContainerJSONName), data, 0o600)
}

// runCompatLinks keep the guest paths of containers created before
// RunLayoutSplit working in a split run directory: a container migrated by
// upgrade keeps its old image layer (/etc/uv/uv.toml, /etc/pip.conf and
// profile.d point at /run/agentbox/config and /run/agentbox/tools/bin) and
// may run a protocol-6 helper that reads /run/agentbox/tools.json. The
// links live in the container-writable rw/ part, so they only change the
// container's own view; host code never follows them.
var runCompatLinks = []string{"tools", "config", paths.ToolsJSONName, paths.ContainerJSONName}

// prepareRunDir creates the directories a container mounts. For a split
// run directory it also creates the ro/ mount point inside rw/ and the
// compatibility links of runCompatLinks.
//
// It runs while the container is stopped and repairs what the container
// may have planted in its writable part: every entry is checked with
// Lstat through a handle confined to rw, a link or special file where a
// directory belongs is removed (never followed) and recreated, and a
// compatibility link with the wrong target is replaced. A real directory
// at a compatibility name is left alone: it only changes the container's
// own view.
func prepareRunDir(runDir string, split bool) error {
	rwPath, ro := runRW(runDir, split), runRO(runDir, split)
	if err := os.MkdirAll(rwPath, 0o700); err != nil {
		return err
	}
	rw, err := rundir.Open(rwPath)
	if err != nil {
		return err
	}
	defer rw.Close()
	files := paths.GuestFilesDirName
	dirs := []string{paths.GuestExecDirName, files, files + "/" + auxfiles.SnapshotSubdirName, files + "/markers"}
	if split {
		dirs = append(dirs, paths.RunRODirName)
	} else {
		// Older containers see the whole run dir, ro content included.
		dirs = append(dirs, "tools", "config")
	}
	for _, d := range dirs {
		if err := rw.EnsureDir(d); err != nil {
			return err
		}
	}
	if !split {
		return nil
	}
	for _, d := range []string{filepath.Join(ro, "tools"), filepath.Join(ro, "config")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	for _, name := range runCompatLinks {
		want := paths.RunRODirName + "/" + name
		if fi, err := rw.Lstat(name); err == nil {
			if fi.IsDir() {
				continue
			}
			if target, err := rw.Readlink(name); err == nil && target == want {
				continue
			}
			if err := rw.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		if err := rw.Symlink(want, name); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// ensureImage pulls the managed image when absent, streaming pull output
// to progress (docs/design/image.md §6; docs/design/container.md §5).
func ensureImage(tag string, progress io.Writer) error {
	present, err := ImagePresent(tag)
	if err != nil {
		return err
	}
	if present {
		return nil
	}
	fmt.Fprintf(progress, "agentbox: pulling %s (not present locally)\n", tag)
	return PullImage(tag, progress)
}

// ImagePresent reports whether tag exists in the local image store.
// `docker image inspect` exits non-zero for a missing image and for
// daemon errors alike; only a "no such image" stderr counts as absent.
func ImagePresent(tag string) (bool, error) {
	_, err := runDocker("image", "inspect", tag)
	if err == nil {
		return true, nil
	}
	if strings.Contains(strings.ToLower(err.Error()), "no such image") {
		return false, nil
	}
	return false, err
}

// PullImage runs `docker pull` with output streamed to w.
func PullImage(tag string, w io.Writer) error {
	return pullImage(w, "pull", tag)
}

func pullImage(w io.Writer, args ...string) error {
	var stderr bytes.Buffer
	cmd := exec.Command(dockerBin, args...)
	cmd.Stdout = w
	cmd.Stderr = io.MultiWriter(w, &stderr)
	if err := cmd.Run(); err != nil {
		return dockerError(err, stderr.String())
	}
	return nil
}

// wrapperUsageExit is agentbox-exec's exit code for an unrecognised
// invocation — what a pre-protocol wrapper answers to --aux-protocol.
const wrapperUsageExit = 90

// Helper compatibility is read from image labels and applied envstate.
const LabelHelperProtocol = "io.agentbox.helper-protocol"
const LabelCommit = "org.opencontainers.image.revision"

func ImageAuxProtocol(image string) (int, error) {
	labels, err := ImageLabels(image)
	if err != nil {
		return 0, err
	}
	n, _ := strconv.Atoi(labels[LabelHelperProtocol])
	return n, nil
}

// ExecAuxProtocol reads applied metadata without executing the helper.
func ExecAuxProtocol(nameOrID string) (int, error) {
	c, err := inspectByNameOrID(nameOrID)
	if err != nil {
		return 0, err
	}
	if c == nil {
		return 0, fmt.Errorf("container missing")
	}
	return AppliedProtocol(*c)
}

func auxProtocol(cmd *exec.Cmd) (int, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == wrapperUsageExit {
			return 0, nil
		}
		return 0, dockerError(err, stderr.String())
	}
	var v int
	if _, err := fmt.Sscanf(strings.TrimSpace(stdout.String()), "%d", &v); err != nil {
		return 0, fmt.Errorf("unexpected agentbox-exec %s output", auxfiles.ProtocolFlag)
	}
	return v, nil
}

// ImagePathExists reports whether guestPath exists in image
// (`test -e`, agentbox doctor, docs/design/grants.md §7). In-container non-zero
// is "absent"; only docker-level failures are errors.
func ImagePathExists(image, guestPath string) (bool, error) {
	var stderr bytes.Buffer
	cmd := exec.Command(dockerBin, "run", "--rm", image, "sh", "-c", `test -e "$1"`, "sh", guestPath)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if cause := DockerExitCause(exitErr.ExitCode(), stderr.String(), ""); cause != "" {
				return false, errors.New("docker: " + cause)
			}
			return false, nil
		}
		return false, dockerError(err, stderr.String())
	}
	return true, nil
}

// ImageGlibc returns `getconf GNU_LIBC_VERSION` from image (doctor,
// docs/design/grants.md §6).
func ImageGlibc(image string) (string, error) {
	out, err := runDocker("run", "--rm", image, "getconf", "GNU_LIBC_VERSION")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// ImageHasCommand reports whether command resolves on the image's PATH
// via `sh -c 'command -v'` (agentbox doctor, docs/design/host-state-and-logging.md §3.2). The name is
// passed as a positional argument, never interpolated into the shell
// string, so callers need not quote it. Any in-container non-zero exit
// is "not resolvable" (dash's command -v returns 127, bash 1); only
// docker-level failures — classified by DockerExitCause — are errors.
func ImageHasCommand(image, command string) (bool, error) {
	var stderr bytes.Buffer
	cmd := exec.Command(dockerBin, "run", "--rm", image, "sh", "-c", `command -v "$1"`, "sh", command)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if cause := DockerExitCause(exitErr.ExitCode(), stderr.String(), ""); cause != "" {
				return false, errors.New("docker: " + cause)
			}
			return false, nil
		}
		return false, dockerError(err, stderr.String())
	}
	return true, nil
}

// DockerVersion returns the docker server version, proving both the CLI
// and the daemon are reachable (`agentbox doctor`, docs/design/host-state-and-logging.md §3.2).
func DockerVersion() (string, error) {
	out, err := runDocker("version", "--format", "{{.Server.Version}}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// ImageDigest resolves tag to its local image ID for the
// agentbox.image-digest label (docs/design/workspace.md §4); "" when unresolvable.
// Comparing a container's label digest against this catches same-tag
// image updates (`:dev` repulled) that a tag comparison cannot.
func ImageDigest(tag string) string {
	out, err := runDocker("image", "inspect", "--format", "{{.Id}}", tag)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// ImageLabels returns Config.Labels for tag.
func ImageLabels(tag string) (map[string]string, error) {
	out, err := runDocker("image", "inspect", "--format", "{{json .Config.Labels}}", tag)
	if err != nil {
		return nil, err
	}
	var labels map[string]string
	if err := json.Unmarshal(out, &labels); err != nil {
		return nil, fmt.Errorf("parsing image labels: %w", err)
	}
	if labels == nil {
		labels = map[string]string{}
	}
	return labels, nil
}

// ImageVersion reads epoch/revision labels. Missing revision is unversioned.
func ImageVersion(tag string) envver.Version {
	labels, err := ImageLabels(tag)
	if err != nil {
		return envver.Version{}
	}
	return release.VersionFromLabels(labels)
}

// LatestVersion is the cached GHCR manifest version, falling back to
// local image labels.
func LatestVersion(imageTag string) envver.Version {
	if m, err := loadRelease(imageTag); err == nil && m != nil {
		return m.Version()
	}
	return ImageVersion(imageTag)
}

// Commit snapshots a container's filesystem as a new image and returns
// the image ID. A non-empty token is recorded as the operation label so
// an interrupted commit can be found again (see commitSnapshot).
func Commit(nameOrID, token string, labels map[string]string) (string, error) {
	args := []string{"commit", "--change", "LABEL " + labelSnapshotMark + "=true"}
	if token != "" {
		args = append(args, "--change", "LABEL "+labelSnapshotOperation+"="+token)
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--change", "LABEL "+k+"="+labels[k])
	}
	out, err := runDocker(append(args, nameOrID)...)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return "", fmt.Errorf("docker commit returned an empty image id")
	}
	return id, nil
}

// RemoveImage removes an image without pruning its untagged parents:
// those are snapshots pruneWorkspaceSnapshots lists and may still protect.
func RemoveImage(id string) error {
	if id == "" {
		return nil
	}
	_, err := runDocker("image", "rm", "--no-prune", id)
	return err
}

func execOutput(nameOrID string, argv []string) (string, error) {
	args := append([]string{"exec", nameOrID}, argv...)
	out, err := runDocker(args...)
	return string(out), err
}

func execRoot(nameOrID string, argv []string) (string, error) {
	args := append([]string{"exec", "-u", "0", nameOrID}, argv...)
	out, err := runDocker(args...)
	return string(out), err
}

// EphemeralCredentialPaths lists per-CLI $HOME-relative credential paths that
// are delivered only for the duration of a session and must be scrubbed on
// container start if left behind by a prior crash or SIGKILL.
var EphemeralCredentialPaths = map[string][]string{
	"agy": agybridge.GuestCredentialPaths(),
}

// cleanupEphemeralCredentials best-effort removes residual ephemeral
// credentials on container start. Skipped for containers running a helper
// older than CleanupProtocol (which predate --cleanup-residual).
func cleanupEphemeralCredentials(c Info) {
	p, err := AppliedProtocol(c)
	if err != nil || p < auxfiles.CleanupProtocol {
		return
	}
	id := c.ID
	if id == "" {
		id = c.Name
	}
	for cli, guestPaths := range EphemeralCredentialPaths {
		_ = CleanupResidualExec(id, cli, guestPaths)
	}
}

// Start starts a created/stopped container by name or ID.
func Start(nameOrID string) error {
	c, e := inspectByNameOrID(nameOrID)
	if e != nil {
		return e
	}
	if c == nil {
		return fmt.Errorf("container not found: %s", displayNameOrID(nameOrID))
	}
	wasRunning := c.Running()
	if err := startContainer(*c, io.Discard); err != nil {
		return err
	}
	if !wasRunning {
		cleanupEphemeralCredentials(*c)
	}
	return nil
}

// statBindSource is replaced by tests whose fixtures name host paths
// that do not exist.
var statBindSource = os.Stat

// checkBindSources refuses to start a container whose bind source is gone:
// dockerd recreates a missing -v source as an empty root-owned directory,
// so the container would start without the granted data. Sources that
// startContainer recreates itself are skipped.
func checkBindSources(c Info) error {
	if missing := missingBindSources(c); len(missing) > 0 {
		return fmt.Errorf("container %s cannot start: bind mount source %s is missing; restore %s, or remove it from the grant and run `agentbox grant apply`", c.Name, missing[0], missing[0])
	}
	return nil
}

// missingBindSources lists c's bind sources that no longer exist, in mount
// order, skipping the ones startContainer recreates itself.
func missingBindSources(c Info) []string {
	internal := map[string]bool{paths.ToolsDir(): true, paths.EmptyDir(): true, paths.UVCacheMountDir(): true}
	var missing []string
	seen := map[string]bool{}
	for _, m := range c.HostMounts {
		if m.Type != "bind" || internal[m.Source] || seen[m.Source] {
			continue
		}
		if _, err := statBindSource(m.Source); errors.Is(err, fs.ErrNotExist) {
			seen[m.Source] = true
			missing = append(missing, m.Source)
		}
	}
	return missing
}

func rawStart(nameOrID string) error {
	_, err := runDocker("start", nameOrID)
	return err
}

// Stop stops a running container by name or ID.
func Stop(nameOrID string) error {
	c, _ := inspectByNameOrID(nameOrID)
	_, err := runDocker("stop", nameOrID)
	if err == nil && c != nil {
		_ = os.Remove(forwardPath(c.RunDir()))
	}
	return err
}

// Remove force-removes a container, running or stopped (docs/design/container.md §6:
// `agentbox unmanage` is the user-driven cleanup path).
func Remove(nameOrID string) error {
	_, err := runDocker("rm", "-f", nameOrID)
	if err == nil {
		_ = linkagent.UnregisterContainer(nameOrID)
	}
	return err
}

// Running reports whether the container is in the running state —
// checked immediately before docker exec so a 125/126/127 from the exec
// itself can be attributed correctly (docs/design/session-execution.md §3).
func Running(nameOrID string) (bool, error) {
	infos, err := inspect([]string{nameOrID})
	if err != nil {
		return false, err
	}
	if len(infos) == 0 {
		return false, fmt.Errorf("container not found: %s", displayNameOrID(nameOrID))
	}
	return infos[0].Running(), nil
}

// maxSampleBytes bounds how much of a docker subprocess's output a
// SampleWriter retains for error classification; the stream itself still
// passes through untouched (docs/design/session-execution.md §1; docs/design/session-execution.md §3).
const maxSampleBytes = 4096

// SampleWriter retains only the first maxSampleBytes bytes written to
// it. Used via io.MultiWriter so sampling never alters the passthrough.
type SampleWriter struct{ buf bytes.Buffer }

func (w *SampleWriter) Write(p []byte) (int, error) {
	if rem := maxSampleBytes - w.buf.Len(); rem > 0 {
		n := len(p)
		if n > rem {
			n = rem
		}
		w.buf.Write(p[:n])
	}
	return len(p), nil
}

func (w *SampleWriter) String() string { return w.buf.String() }

// dockerExitPrefixes identify output produced by the docker
// client/daemon rather than by the command inside the container
// (docs/design/session-execution.md §3).
var dockerExitPrefixes = []string{
	"Error response from daemon",
	"docker: Error response from daemon",
	"OCI runtime exec failed",
	`exec: "`,
}

// DockerExitCause inspects a docker client non-zero exit: 125/126/127
// corroborated by docker-flavored output means the in-container command
// never ran. Returns the first offending output line, or "" when the
// exit code belongs to the command itself and must be forwarded as-is.
// Both streams are checked: under `docker exec -i` a runtime failure can
// arrive on stdout.
func DockerExitCause(code int, stderrSample, stdoutSample string) string {
	if code != 125 && code != 126 && code != 127 {
		return ""
	}
	for _, sample := range []string{stderrSample, stdoutSample} {
		s := strings.TrimSpace(sample)
		for _, p := range dockerExitPrefixes {
			if strings.HasPrefix(s, p) {
				if i := strings.IndexByte(s, '\n'); i >= 0 {
					s = s[:i]
				}
				return s
			}
		}
	}
	return ""
}

// StartWorkspace is the explicit provisioning recovery entry point.
func StartWorkspace(root, profile, image string, w io.Writer) (*Info, bool, error) {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id := workspace.ID(root, profile)
	unlock, err := LockExclusive(id)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	if err := prepareBeforeStart(id, image); err != nil {
		return nil, false, err
	}
	provision, err := lockProvision(id)
	if err != nil {
		return nil, false, err
	}
	defer provision()
	st, err := envstate.Load(id)
	if err != nil {
		return nil, false, err
	}
	if st != nil && st.Operation != nil {
		if st.Operation.Kind != envstate.OpCreate {
			return nil, false, PendingOperation(st)
		}
		if st.Operation.TargetImage != "" {
			image = st.Operation.TargetImage
		}
		return createWithProgress(root, profile, id, image, st, w)
	}
	return ensureLocked(root, profile, id, image, w)
}

// CheckWritable refuses writes driven by an older helper contract or schema.
func CheckWritable(id string) error {
	st, err := envstate.Load(id)
	if err != nil {
		return err
	}
	if st != nil && st.HelperProtocol > auxfiles.ProtocolVersion {
		return fmt.Errorf("container helper requires a newer Agentbox CLI; install a newer CLI")
	}
	c, err := Find(id)
	if errors.Is(err, ErrActiveMissing) {
		// Nothing to write through; HOME users are still checked by
		// HomeReferrers against the live containers.
		c, err = nil, nil
	}
	if err != nil {
		return err
	}
	if c != nil {
		p, err := AppliedProtocol(*c)
		if err != nil {
			return err
		}
		if p > auxfiles.ProtocolVersion {
			return fmt.Errorf("container helper requires a newer Agentbox CLI; install a newer CLI")
		}
	}
	return nil
}

func checkWorkspaceDaemon(root, profile string) error {
	if _, err := containerUser(); err != nil {
		return err
	}
	rootless, err := dockerRootless()
	if err != nil {
		return err
	}
	if !rootless {
		return nil
	}
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	network, err := grants.LoadNetwork(root, profile)
	if err != nil {
		return fmt.Errorf("workspace grant: %w", err)
	}
	return checkRootlessNetwork(network)
}

// A bare Docker --env CONDARC, --env CUDA_HOME or --env UV_PYTHON_INSTALL_DIR
// unsets image-inherited state only when the variable is absent in the Docker
// client. Conda, CUDA and the uv Python directory are explicit container
// settings, so host values must never override either that unset or the
// generated configuration.
func withoutClearedEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if name != "CONDARC" && name != "CUDA_HOME" && name != uvPythonEnv {
			out = append(out, kv)
		}
	}
	return out
}

// Source containers used by image-file/helper recovery carry the acceptance
// scope too, so a resumed e2e operation can inspect its own temporary source.
func runScopedCreate(args ...string) ([]byte, error) {
	prefix := []string{"create"}
	if isolatedDiscovery {
		prefix = append(prefix, "--label", LabelHomeVolume+"="+homes.VolumeName)
	}
	return runDocker(append(prefix, args...)...)
}

// runMounts are the two mounts of a split run directory (RunLayoutSplit):
// rw/ at /run/agentbox and ro/ read-only at /run/agentbox/ro. The run
// directory root, which holds the reaper control socket and proxy
// registrations, is never mounted.
func runMounts(dir string) []homes.Mount {
	return []homes.Mount{
		{Type: "bind", Source: paths.RunRWDir(dir), Target: paths.GuestRunDir},
		{Type: "bind", Source: paths.RunRODir(dir), Target: paths.GuestRODir, ReadOnly: true},
	}
}
