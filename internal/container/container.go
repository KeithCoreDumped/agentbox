// Package container wraps the `docker` CLI: label-based discovery,
// create/start/stop/rm, and provisioning. See
// docs/design/02-workspace-and-container.md §§4,6,9,14.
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
	"runtime"
	"strconv"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/metadata"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Labels applied at docker create; agentbox.workspace-id is the discovery
// key (design 02 §4).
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
)

// ErrActiveExec is returned by Recreate when an exec-id flock is still
// held — a live session is using the container (design 02 §11).
var ErrActiveExec = errors.New("workspace has an active session; stop it before recreating")

// dockerBin names the docker CLI; tests point it at a stub.
var dockerBin = "docker"

// ErrDockerNotFound marks a missing docker CLI (as opposed to a daemon
// or command failure). Callers may treat it as "agentbox is inert" —
// without docker no managed path can ever run.
var ErrDockerNotFound = errors.New("docker CLI not found in PATH")

// Info is one agentbox container discovered via docker inspect.
type Info struct {
	ID         string
	Name       string
	Image      string
	State      string // created | running | exited | ...
	Labels     map[string]string
	HostMounts []homes.Mount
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
// stale on upgrade (design 02 §15.4).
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

// Find returns the container carrying label agentbox.workspace-id=id,
// or nil when none exists. Discovery is by label, not name, so a user's
// `docker rename` cannot hide a container (design 02 §4).
func Find(workspaceID string) (*Info, error) {
	infos, err := discover("label=" + LabelWorkspaceID + "=" + workspaceID)
	if err != nil {
		return nil, err
	}
	if len(infos) == 0 {
		return nil, nil
	}
	return &infos[0], nil
}

// List returns every container labelled agentbox.managed=true, including
// ones whose workspace is no longer managed or whose path no longer
// exists (design 02 §11, 04 §2).
func List() ([]Info, error) {
	return discover("label=" + LabelManaged + "=true")
}

// discover resolves `docker ps -aq --filter ...` to IDs, then inspects
// them. Labels cannot be taken from `docker ps --format '{{json .}}'`:
// there they arrive as a comma-joined string in which a comma inside a
// label value (a legal path like /Users/.../a,b) is unrecoverable.
// `docker inspect` reports Config.Labels as a real JSON map.
func discover(filters ...string) ([]Info, error) {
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
	ID    string `json:"Id"`
	Name  string `json:"Name"` // docker reports names with a leading "/"
	State struct {
		Status string `json:"Status"`
	} `json:"State"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		Mounts []inspectMount `json:"Mounts"`
		Binds  []string       `json:"Binds"`
	} `json:"HostConfig"`
}

type inspectMount struct {
	Type          string `json:"Type"`
	Source        string `json:"Source"`
	Target        string `json:"Target"`
	VolumeOptions *struct {
		NoCopy  bool   `json:"NoCopy"`
		Subpath string `json:"Subpath"`
	} `json:"VolumeOptions"`
}

func inspect(ids []string) ([]Info, error) {
	out, err := runDocker(append([]string{"inspect"}, ids...)...)
	if err != nil {
		return nil, err
	}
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
		infos = append(infos, Info{
			ID:         c.ID,
			Name:       strings.TrimPrefix(c.Name, "/"),
			Image:      c.Config.Image,
			State:      c.State.Status,
			Labels:     labels,
			HostMounts: hostMounts(c.HostConfig.Mounts),
		})
	}
	return infos, nil
}

func hostMounts(raw []inspectMount) []homes.Mount {
	out := make([]homes.Mount, 0, len(raw))
	for _, m := range raw {
		hm := homes.Mount{Type: m.Type, Source: m.Source, Target: m.Target}
		if m.VolumeOptions != nil {
			hm.Subpath = m.VolumeOptions.Subpath
			hm.NoCopy = m.VolumeOptions.NoCopy
		}
		out = append(out, hm)
	}
	return out
}

func runDocker(args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(dockerBin, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, dockerError(err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// dockerError normalizes docker CLI failures: a missing binary is
// ErrDockerNotFound; a non-zero exit carries stderr's first lines.
func dockerError(err error, stderr string) error {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return ErrDockerNotFound
	}
	if msg := strings.TrimSpace(stderr); msg != "" {
		return fmt.Errorf("docker: %s", msg)
	}
	return fmt.Errorf("docker: %w", err)
}

// Ensure returns the running container for (root, profile), creating and
// starting it as needed (design 02 §9). The provisioning flock
// (locks/<workspace-id>.lock) serializes find/create/start only; docker
// exec never runs under it, so concurrent sessions are not serialized.
// created reports whether docker create ran during this call. progress
// receives image-pull output — session callers pass stderr so the CLI's
// stdout stays protocol-clean.
//
// Every path that ends with a running container also ensures the
// per-container reaper is running (design 03 §4).
func Ensure(root, profile, imageTag string, progress io.Writer) (*Info, bool, error) {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id := workspace.ID(root, profile)
	name := workspace.ContainerName(root, profile)

	unlock, err := lockProvision(id)
	if err != nil {
		return nil, false, err
	}
	defer unlock()
	return ensureLocked(root, profile, id, name, imageTag, progress)
}

func lockProvision(workspaceID string) (func() error, error) {
	unlock, err := fslock.Lock(filepath.Join(paths.LocksDir(), workspaceID+".lock"))
	if err != nil {
		return nil, fmt.Errorf("acquiring provisioning lock: %w", err)
	}
	return unlock, nil
}

func ensureLocked(root, profile, id, name, imageTag string, progress io.Writer) (*Info, bool, error) {
	c, err := Find(id)
	if err != nil {
		return nil, false, err
	}
	if c != nil {
		if err := checkExistingHome(*c, id); err != nil {
			return nil, false, err
		}
		if c.HomeLayout() == homes.LayoutVersion {
			if err := statWorkspaceHome(root, profile, id, imageTag); err != nil {
				return nil, false, err
			}
		}
		if c.Running() {
			startReaper(c.Name, progress)
			return c, false, nil
		}
		// Stopped: refresh container.json, then start (design 02 §9).
		if err := writeRunMetadata(paths.RunDir(c.Name), root, profile, id, imageTag); err != nil {
			return nil, false, err
		}
		if err := Start(c.ID); err != nil {
			return nil, false, err
		}
		c.State = "running"
		startReaper(c.Name, progress)
		return c, false, nil
	}

	g, err := prepareCreate(root, profile, imageTag, progress)
	if err != nil {
		return nil, false, err
	}
	return createLocked(root, profile, id, name, imageTag, g, progress)
}

// prepareCreate loads the grant and makes sure the image is present —
// everything create needs that can fail before docker is touched.
// Grants are read only when creating; an existing container is reused
// even if the grant file is now invalid (design 02 §15.4).
func prepareCreate(root, profile, imageTag string, progress io.Writer) (grants.Grant, error) {
	g, err := grants.Load(root, profile)
	if err != nil {
		return grants.Grant{}, fmt.Errorf("workspace grant: %w", err)
	}
	if err := ensureImage(imageTag, progress); err != nil {
		return grants.Grant{}, err
	}
	return g, nil
}

func createLocked(root, profile, id, name, imageTag string, g grants.Grant, progress io.Writer) (*Info, bool, error) {
	user, home, err := createHostUser(root)
	if err != nil {
		return nil, false, err
	}
	if homes.CoversCLIState(root, home) {
		return nil, false, fmt.Errorf("workspace %s covers CLI state under %s", root, home)
	}
	for _, m := range g.Mounts {
		if homes.CoversCLIState(m.Path, home) {
			return nil, false, fmt.Errorf("grant mount %s covers CLI state under %s", m.Path, home)
		}
	}
	if err := ensureWorkspaceHome(root, profile, id, imageTag); err != nil {
		return nil, false, err
	}
	runDir := paths.RunDir(name)
	if err := writeRunMetadata(runDir, root, profile, id, imageTag); err != nil {
		return nil, false, err
	}
	if err := grants.WriteSnapshot(runDir, g); err != nil {
		return nil, false, err
	}
	args := createArgs(name, root, profile, id, imageTag, ImageDigest(imageTag), runDir, user, home, g)
	if _, err := runDocker(args...); err != nil {
		// `docker create --name` is atomic; a name conflict means a
		// racing agentbox won — re-query by label as the fallback
		// (design 02 §9).
		if c, ferr := Find(id); ferr == nil && c != nil {
			if !c.Running() {
				if serr := Start(c.ID); serr != nil {
					return nil, false, serr
				}
				c.State = "running"
			}
			startReaper(c.Name, progress)
			return c, false, nil
		}
		return nil, false, err
	}
	if err := Start(name); err != nil {
		return nil, false, err
	}
	if err := ensureContainerUser(name, progress); err != nil {
		_ = Remove(name)
		return nil, false, err
	}
	c, err := Find(id)
	if err != nil {
		return nil, false, err
	}
	if c == nil {
		return nil, false, fmt.Errorf("container %s was created but could not be found", name)
	}
	if err := homes.CheckWorkspaceMounts(c.HostMounts, home, id); err != nil {
		_ = Remove(name)
		return nil, false, fmt.Errorf("home mount: %w", err)
	}
	startReaper(c.Name, progress)
	return c, true, nil
}

// Recreate deletes the workspace container (if any) and creates it
// again under the current image, profile, and grant file (design 02 §11).
// It refuses to run while an exec lock is held.
func Recreate(root, profile, imageTag string, progress io.Writer) (*Info, error) {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	id := workspace.ID(root, profile)
	name := workspace.ContainerName(root, profile)

	unlock, err := lockProvision(id)
	if err != nil {
		return nil, err
	}
	defer unlock()

	c, err := Find(id)
	if err != nil {
		return nil, err
	}
	if c != nil {
		held, err := heldExecLocks(c.Name)
		if err != nil {
			return nil, err
		}
		if len(held) > 0 {
			return nil, ErrActiveExec
		}
		// Validate the grant and ready the image before removing, so a
		// bad grant file or a failed pull leaves the old container.
		g, err := prepareCreate(root, profile, imageTag, progress)
		if err != nil {
			return nil, err
		}
		if _, _, err := createHostUser(root); err != nil {
			return nil, err
		}
		fmt.Fprintf(progress, "agentbox: recreating %s; packages installed inside the container with sudo will be lost\n", c.Name)
		if c.HomeLayout() == "" || c.HomeLayout() != homes.LayoutVersion {
			fmt.Fprintf(progress, "agentbox: old shared HOME history will not appear in the new container; remove the old %s volume separately when no old containers use it\n", homes.LegacyVolumeName(profile))
		}
		if err := Remove(c.ID); err != nil {
			return nil, err
		}
		_ = os.RemoveAll(paths.RunDir(c.Name))
		info, _, err := createLocked(root, profile, id, name, imageTag, g, progress)
		return info, err
	}
	info, _, err := ensureLocked(root, profile, id, name, imageTag, progress)
	return info, err
}

// HeldExecLocks returns exec-id lock files under run/<container>/exec/
// that are currently held by a live session.
func HeldExecLocks(containerName string) ([]string, error) {
	return heldExecLocks(containerName)
}

func heldExecLocks(containerName string) ([]string, error) {
	dir := paths.RunExecDir(containerName)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var held []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".lock") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		unlock, acquired, err := fslock.TryLock(path)
		if err != nil {
			return nil, err
		}
		if !acquired {
			held = append(held, e.Name())
			continue
		}
		_ = unlock()
	}
	return held, nil
}

// createArgs builds the `docker create` invocation of design 02 §6:
// --init for tini reaping, the full label set, fixed container env,
// workspace + run-dir bind mounts, the per-workspace HOME subpath, and
// `sleep infinity` as the long-lived main process.
func createArgs(name, root, profile, id, imageTag, digest, runDir, user, home string, g grants.Grant) []string {
	project := workspace.Project(root)
	args := []string{"create", "--name", name, "--init"}
	for _, l := range [][2]string{
		{LabelManaged, "true"},
		{LabelSchema, "1"},
		{LabelWorkspace, root},
		{LabelWorkspaceID, id},
		{LabelProject, project},
		{LabelProfile, profile},
		{LabelImage, imageTag},
		{LabelImageDigest, digest},
		{LabelGrantsDigest, grants.Digest(g)},
		{LabelCreatedBy, "agentbox"},
		{LabelHomeLayout, homes.LayoutVersion},
		{LabelHomeVolume, homes.VolumeName},
		{LabelHomeID, id},
	} {
		args = append(args, "--label", l[0]+"="+l[1])
	}
	if u := platform.ContainerUser(); u != "" {
		args = append(args, "--user", u)
	}
	for _, e := range [][2]string{
		{"HOME", home},
		{"USER", user},
		{"AGENTBOX_MANAGED", "1"},
		{"AGENTBOX_WORKSPACE", root},
		{"AGENTBOX_WORKSPACE_ID", id},
		{"AGENTBOX_PROJECT", project},
		{"AGENTBOX_PROFILE", profile},
		{"AGENTBOX_HOST_PLATFORM", runtime.GOOS},
		{"AGENTBOX_GUEST_PLATFORM", "linux"},
	} {
		args = append(args, "-e", e[0]+"="+e[1])
	}
	args = append(args,
		// Path identity: the workspace mounts at its own canonical
		// path, never /workspace (design 02 §1).
		"-v", root+":"+root,
		"-v", runDir+":"+paths.GuestRunDir,
		"--mount", homes.CreateMountSpec(home, id))
	for _, m := range g.Mounts {
		spec := m.Path + ":" + m.Path
		if m.Mode == grants.MountModeRO {
			spec += ":ro"
		}
		args = append(args, "-v", spec)
	}
	primaryGID := os.Getgid()
	seenGID := map[int]bool{}
	for _, d := range g.Devices {
		args = append(args, "--device", d.Path)
		if d.GID == primaryGID || seenGID[d.GID] {
			continue
		}
		seenGID[d.GID] = true
		args = append(args, "--group-add", strconv.Itoa(d.GID))
	}
	args = append(args, imageTag, "sleep", "infinity")
	return args
}

// ensureContainerUser runs agentbox-exec --ensure-user as root so sudo
// can resolve the host uid on Linux and macOS (design 02 §6).
func ensureContainerUser(nameOrID string, progress io.Writer) error {
	uid := strconv.Itoa(os.Getuid())
	gid := strconv.Itoa(os.Getgid())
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
// bind-mounted at /run/agentbox (design 02 §§6,10). The host rewrites it
// before every create and start so it survives stop/start cycles. It
// never carries secrets or session content.
func writeRunMetadata(runDir, root, profile, id, imageTag string) error {
	if err := os.MkdirAll(filepath.Join(runDir, paths.GuestExecDirName), 0o700); err != nil {
		return err
	}
	// Image updates recreate or restart the container; drop the cached
	// agentbox-exec protocol so the next session re-probes.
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
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(runDir, "container.json"), data, 0o600)
}

// ensureImage pulls the managed image when absent, streaming pull output
// to progress (design 02 §§5,9).
func ensureImage(tag string, progress io.Writer) error {
	present, err := ImagePresent(tag)
	if err != nil {
		return err
	}
	if present {
		return nil
	}
	fmt.Fprintf(progress, "agentbox: image %s not present locally, pulling\n", tag)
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
	var stderr bytes.Buffer
	cmd := exec.Command(dockerBin, "pull", tag)
	cmd.Stdout = w
	cmd.Stderr = io.MultiWriter(w, &stderr)
	if err := cmd.Run(); err != nil {
		return dockerError(err, stderr.String())
	}
	return nil
}

// RunImage executes `docker run --rm <image> <argv...>` with stdout and
// stderr passed straight through, and returns the in-container command's
// exit code. Used by the version probe (design 01 §8): the run is
// ephemeral and must never leave a container behind — hence --rm.
// A non-nil error means docker itself failed — the client could not
// start, or it exited 125/126/127 with docker-flavored stderr — so the
// in-container command never ran (design 03 §3).
func RunImage(image string, argv []string, stdout, stderr io.Writer) (int, error) {
	args := append([]string{"run", "--rm", image}, argv...)
	var errHead SampleWriter
	cmd := exec.Command(dockerBin, args...)
	cmd.Stdout = stdout
	cmd.Stderr = io.MultiWriter(stderr, &errHead)
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if cause := DockerExitCause(exitErr.ExitCode(), errHead.String(), ""); cause != "" {
				return 0, errors.New("docker: " + cause)
			}
			return exitErr.ExitCode(), nil
		}
		return 0, dockerError(err, "")
	}
	return 0, nil
}

// ImageCLIVersion returns the stdout of `<cliPath> --version` run in a
// throwaway container. Used by `agentbox doctor` and the post-update
// version check (design 01 §8).
func ImageCLIVersion(image, cliPath string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(dockerBin, "run", "--rm", image, cliPath, "--version")
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", dockerError(err, stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

// wrapperUsageExit is agentbox-exec's exit code for an unrecognised
// invocation — what a pre-protocol wrapper answers to --aux-protocol.
const wrapperUsageExit = 90

// ImageAuxProtocol returns the auxiliary-file protocol printed by
// `agentbox-exec --aux-protocol` in a throwaway container of image
// (`agentbox doctor`, design 02 §8.4). 0 means the wrapper predates the
// flag (an old image); any other failure is an error.
func ImageAuxProtocol(image string) (int, error) {
	return auxProtocol(exec.Command(dockerBin, "run", "--rm", image, GuestExecBin, auxfiles.ProtocolFlag))
}

// ExecAuxProtocol is ImageAuxProtocol against the running container
// itself, so it reports the wrapper sessions will actually use — a
// stale container keeps its old wrapper after `agentbox image update`
// retags the image (design 02 §§5, 8.4).
func ExecAuxProtocol(nameOrID string) (int, error) {
	return auxProtocol(exec.Command(dockerBin, "exec", nameOrID, GuestExecBin, auxfiles.ProtocolFlag))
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
// (`test -e`, agentbox doctor, design 02 §15.6). In-container non-zero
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
// design 02 §15.5).
func ImageGlibc(image string) (string, error) {
	out, err := runDocker("run", "--rm", image, "getconf", "GNU_LIBC_VERSION")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// ImageHasCommand reports whether command resolves on the image's PATH
// via `sh -c 'command -v'` (agentbox doctor, design 04 §3). The name is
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
// and the daemon are reachable (`agentbox doctor`, design 04 §3).
func DockerVersion() (string, error) {
	out, err := runDocker("version", "--format", "{{.Server.Version}}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// ImageDigest resolves tag to its local image ID for the
// agentbox.image-digest label (design 02 §4); "" when unresolvable.
// Comparing a container's label digest against this catches same-tag
// image updates (`:dev` repulled) that a tag comparison cannot.
func ImageDigest(tag string) string {
	out, err := runDocker("image", "inspect", "--format", "{{.Id}}", tag)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// Start starts a created/stopped container by name or ID.
func Start(nameOrID string) error {
	_, err := runDocker("start", nameOrID)
	return err
}

// Stop stops a running container by name or ID.
func Stop(nameOrID string) error {
	_, err := runDocker("stop", nameOrID)
	return err
}

// Remove force-removes a container, running or stopped (design 02 §11:
// `agentbox rm` is the user-driven cleanup path).
func Remove(nameOrID string) error {
	_, err := runDocker("rm", "-f", nameOrID)
	return err
}

// Running reports whether the container is in the running state —
// checked immediately before docker exec so a 125/126/127 from the exec
// itself can be attributed correctly (design 03 §3).
func Running(nameOrID string) (bool, error) {
	infos, err := inspect([]string{nameOrID})
	if err != nil {
		return false, err
	}
	if len(infos) == 0 {
		return false, fmt.Errorf("container not found: %s", nameOrID)
	}
	return infos[0].Running(), nil
}

// maxSampleBytes bounds how much of a docker subprocess's output a
// SampleWriter retains for error classification; the stream itself still
// passes through untouched (design 03 §§1,3).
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
// (design 03 §3).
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
