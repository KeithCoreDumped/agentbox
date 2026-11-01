package container

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"io"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
)

var errHomeVolumeAbsent = errors.New("home volume not created")

func checkExistingHome(c Info, id string) error {
	notes := homes.ContainerNotes(c.HomeLayout(), c.HomeVolume(), c.HomeID(), id)
	for _, n := range notes {
		if n == homes.NoteError {
			return fmt.Errorf("container %s HOME layout is invalid (labels layout=%q volume=%q home-id=%q); run `agentbox doctor`",
				c.Name, c.HomeLayout(), c.HomeVolume(), c.HomeID())
		}
	}
	if c.HomeLayout() == homes.LayoutVersion {
		if err := homes.CheckWorkspaceMounts(c.HostMounts, mustHome(), id); err != nil {
			return fmt.Errorf("container %s home mount: %w", c.Name, err)
		}
	}
	return nil
}

func mustHome() string {
	_, home, err := platform.HostUser()
	if err != nil {
		return ""
	}
	return home
}

func ensureWorkspaceHome(root, profile, id, imageTag string) error {
	if !homes.ValidID(id) {
		return fmt.Errorf("workspace id %q is not valid", id)
	}
	if err := ensureHomeVolume(); err != nil {
		return err
	}
	if err := initHomeRoot(imageTag); err != nil {
		return err
	}
	if err := requireVolumeSubpath(); err != nil {
		return err
	}
	ident := homes.NewIdentity(root, profile, id)
	_, err := runHomeHelper(imageTag, nil, []string{
		GuestExecBin, "--home-ensure", homes.GuestRoot, id, ident.Workspace, ident.Profile, ident.Layout,
	}, nil)
	if err != nil {
		return fmt.Errorf("preparing workspace HOME: %w", err)
	}
	return prepareToolMountPoints(id, imageTag)
}

// toolMountPointScript creates each component of the HOME-relative tool
// update mount points as the container user. Docker creates missing mount
// points as root, which made ~/.codex, ~/.grok and ~/.local unwritable;
// components left root-owned that way are handed back.
const toolMountPointScript = `set -eu
cd "$1"; uid=$2; gid=$3; shift 3
for rel do
  p=
  for part in $(printf '%s' "$rel" | tr / ' '); do
    p=${p:+$p/}$part
    if [ -L "$p" ]; then echo "HOME path $p is a symlink" >&2; exit 1; fi
    if [ ! -e "$p" ]; then
      mkdir -m 700 "$p"; chown "$uid:$gid" "$p"
    elif [ "$uid" != 0 ] && [ "$(stat -c %u "$p")" = 0 ]; then
      chown -h "$uid:$gid" "$p"; chmod 700 "$p"
    fi
  done
done`

// prepareToolMountPoints runs as root so it can repair HOMEs created
// before the mount points were prepared; only the HOME volume is mounted.
func prepareToolMountPoints(id, image string) error {
	cu, err := containerUser()
	if err != nil {
		return err
	}
	uid, gid, ok := strings.Cut(cu, ":")
	if !ok {
		return fmt.Errorf("invalid container user %q", cu)
	}
	args := []string{"run", "--rm", "--network", "none", "--user", "0",
		"--mount", "type=volume,src=" + homes.VolumeName + ",dst=" + homes.GuestRoot,
		"--entrypoint", "sh", image, "-c", toolMountPointScript, "sh",
		path.Join(homes.GuestRoot, homes.HomeRel(id)), uid, gid}
	if _, err := runDocker(append(args, homes.ToolUpdateDirs...)...); err != nil {
		return fmt.Errorf("preparing HOME tool mount points: %w", err)
	}
	return nil
}

func initHomeRoot(image string) error {
	cu, err := containerUser()
	if err != nil {
		return err
	}
	uid, gid, ok := strings.Cut(cu, ":")
	if !ok {
		return fmt.Errorf("invalid container user %q", cu)
	}
	args := []string{"run", "--rm", "--user", "0", "--mount", "type=volume,src=" + homes.VolumeName + ",dst=" + homes.GuestRoot,
		image, GuestExecBin, "--home-init", homes.GuestRoot, uid, gid}
	_, err = runDocker(args...)
	if err != nil {
		return fmt.Errorf("initializing home volume: %w", err)
	}
	return nil
}

func statWorkspaceHome(root, profile, id, imageTag string) error {
	out, err := runHomeHelper(imageTag, nil, []string{
		GuestExecBin, "--home-stat", homes.GuestRoot, id,
	}, nil)
	if err != nil {
		return fmt.Errorf("workspace HOME identity: %w", err)
	}
	var ent homes.Entry
	if err := json.Unmarshal(out, &ent); err != nil {
		return fmt.Errorf("workspace HOME identity: %w", err)
	}
	if ent.Error != "" {
		return fmt.Errorf("workspace HOME identity: %s", ent.Error)
	}
	want := homes.NewIdentity(root, profile, id)
	if err := ent.Identity.Check(want); err != nil {
		return fmt.Errorf("workspace HOME identity: %w", err)
	}
	if !ent.Home {
		return fmt.Errorf("workspace HOME subdirectory homes/%s/home is missing", id)
	}
	return nil
}

// EnsureHomeVolume creates agentbox-homes-v1 with Agentbox labels, or
// verifies an existing volume's labels.
func EnsureHomeVolume() error { return ensureHomeVolume() }

func ensureHomeVolume() error {
	labels, err := volumeLabels(homes.VolumeName)
	if errors.Is(err, errHomeVolumeAbsent) {
		args := []string{"volume", "create"}
		for k, v := range homes.VolumeLabels() {
			args = append(args, "--label", k+"="+v)
		}
		args = append(args, homes.VolumeName)
		if _, err := runDocker(args...); err != nil {
			return fmt.Errorf("creating home volume: %w", err)
		}
		labels, err = volumeLabels(homes.VolumeName)
	}
	if err != nil {
		return err
	}
	return homes.CheckVolumeLabels(labels)
}

func volumeLabels(name string) (map[string]string, error) {
	out, err := runDocker("volume", "inspect", name)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no such volume") {
			return nil, errHomeVolumeAbsent
		}
		return nil, err
	}
	var raw []struct {
		Name   string            `json:"Name"`
		Labels map[string]string `json:"Labels"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("parsing docker volume inspect: %w", err)
	}
	if len(raw) == 0 {
		return nil, errHomeVolumeAbsent
	}
	labels := raw[0].Labels
	if labels == nil {
		labels = map[string]string{}
	}
	return labels, nil
}

func requireVolumeSubpath() error {
	v, err := DockerVersion()
	if err != nil {
		return err
	}
	if !homes.DockerSupportsSubpath(v) {
		return fmt.Errorf("docker engine %s does not support volume-subpath (need 26.1+); refusing to fall back to a shared HOME or host bind mount", v)
	}
	return nil
}

func runHomeHelper(image string, extra []string, argv []string, stdin io.Reader) ([]byte, error) {
	cu, err := containerUser()
	if err != nil {
		return nil, err
	}
	args := []string{"run", "--rm"}
	if stdin != nil {
		args = append(args, "-i")
	}
	if cu != "" {
		args = append(args, "--user", cu)
	}
	name, _, err := platform.HostUser()
	if err != nil {
		return nil, err
	}
	args = append(args,
		"-e", "HOME=/tmp",
		"-e", "USER="+name,
		"--mount", "type=volume,src="+homes.VolumeName+",dst="+homes.GuestRoot,
	)
	args = append(args, extra...)
	args = append(args, image)
	args = append(args, argv...)
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(dockerBin, args...)
	cmd.Stdout = &stdout
	cmd.Stdin = stdin
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if strings.Contains(msg, "usage:") || strings.Contains(msg, "--home-") {
			return nil, fmt.Errorf("image %s agentbox-exec does not support HOME volume helpers; run `agentbox image pull`", image)
		}
		return nil, dockerError(err, stderr.String())
	}
	return stdout.Bytes(), nil
}

// HomeVolumeInfo returns labels of the Agentbox HOME volume, or
// ErrHomeVolumeAbsent when it has not been created.
func HomeVolumeInfo() (map[string]string, error) {
	return volumeLabels(homes.VolumeName)
}

func verifyHomeVolume() error {
	labels, err := volumeLabels(homes.VolumeName)
	if err != nil {
		return err
	}
	return homes.CheckVolumeLabels(labels)
}

// ErrHomeVolumeAbsent is returned when agentbox-homes-v1 does not exist.
func ErrHomeVolumeAbsent() error { return errHomeVolumeAbsent }

// IsHomeVolumeAbsent reports whether err means the volume is missing.
func IsHomeVolumeAbsent(err error) bool { return errors.Is(err, errHomeVolumeAbsent) }

// ListHomeEntries runs the helper against the volume. image is the
// managed image used for the helper container.
func ListHomeEntries(image string) ([]homes.Entry, error) {
	if err := verifyHomeVolume(); err != nil {
		if errors.Is(err, errHomeVolumeAbsent) {
			return nil, nil
		}
		return nil, err
	}
	out, err := runHomeHelper(image, nil, []string{GuestExecBin, "--home-list", homes.GuestRoot}, nil)
	if err != nil {
		return nil, err
	}
	return homes.ParseEntries(out)
}

// ExportHome writes a tar of homes/<id> to w.
func ExportHome(image, id string, w io.Writer) error {
	if err := verifyHomeVolume(); err != nil {
		return err
	}
	cu, err := containerUser()
	if err != nil {
		return err
	}
	name, _, err := platform.HostUser()
	if err != nil {
		return err
	}
	args := []string{"run", "--rm"}
	if cu != "" {
		args = append(args, "--user", cu)
	}
	args = append(args,
		"-e", "HOME=/tmp",
		"-e", "USER="+name,
		"--mount", "type=volume,src="+homes.VolumeName+",dst="+homes.GuestRoot,
		image, GuestExecBin, "--home-export", homes.GuestRoot, id,
	)
	var stderr bytes.Buffer
	cmd := exec.Command(dockerBin, args...)
	cmd.Stdout = w
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return dockerError(err, stderr.String())
	}
	return nil
}

// ImportHome extracts a tar from r into the volume.
func ImportHome(image string, r io.Reader, replaceID string) (string, error) {
	if err := checkAllWritableStates(); err != nil {
		return "", err
	}
	if err := RequireLocalImage(image); err != nil {
		return "", err
	}
	if err := ensureHomeVolume(); err != nil {
		return "", err
	}
	if err := initHomeRoot(image); err != nil {
		return "", err
	}
	argv := []string{GuestExecBin, "--home-import", homes.GuestRoot}
	if replaceID != "" {
		argv = append(argv, "--replace", replaceID)
	}
	out, err := runHomeHelper(image, nil, argv, r)
	if err != nil {
		return "", err
	}
	var got struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		return "", err
	}
	return got.ID, nil
}

// RemoveHome deletes homes/<id> from the volume.
func RemoveHome(image, id string) error {
	if err := CheckWritable(id); err != nil {
		return err
	}
	if err := RequireLocalImage(image); err != nil {
		return err
	}
	_, err := runHomeHelper(image, nil, []string{GuestExecBin, "--home-rm", homes.GuestRoot, id}, nil)
	return err
}

// HomeReferrers finds every Docker container mounting this HOME subpath,
// including containers without Agentbox labels.
func HomeReferrers(id string) ([]string, error) {
	if !homes.ValidID(id) {
		return nil, fmt.Errorf("invalid workspace ID")
	}
	out, err := runDocker("ps", "-aq", "--filter", "volume="+homes.VolumeName)
	if err != nil {
		return nil, err
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, nil
	}
	infos, err := inspect(ids)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, c := range infos {
		if c.HomeID() == id || (c.HomeLayout() == homes.LayoutVersion && c.WorkspaceID() == id) {
			names = append(names, c.Name)
			continue
		}
		for _, m := range c.HostMounts {
			if m.Type == "volume" && m.Source == homes.VolumeName && m.Subpath == homes.HomeRel(id) {
				names = append(names, c.Name)
				break
			}
		}
	}
	return names, nil
}

// RunningHomeReferrers finds running containers mounting one HOME,
// including containers without Agentbox labels.
func RunningHomeReferrers(id string) ([]string, error) {
	if !homes.ValidID(id) {
		return nil, fmt.Errorf("invalid workspace ID")
	}
	ids, err := psIDs("volume=" + homes.VolumeName)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	infos, err := inspect(ids)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, c := range infos {
		if !c.Running() {
			continue
		}
		for _, m := range c.HostMounts {
			if m.Type == "volume" && m.Source == homes.VolumeName && m.Subpath == homes.HomeRel(id) {
				names = append(names, c.Name)
				break
			}
		}
	}
	return names, nil
}

// BackupVolume tars the entire named volume to w.
func BackupVolume(image string, w io.Writer) error {
	if err := verifyHomeVolume(); err != nil {
		return err
	}
	cu, err := containerUser()
	if err != nil {
		return err
	}
	name, _, err := platform.HostUser()
	if err != nil {
		return err
	}
	args := []string{"run", "--rm"}
	if cu != "" {
		args = append(args, "--user", cu)
	}
	args = append(args,
		"-e", "HOME=/tmp",
		"-e", "USER="+name,
		"--mount", "type=volume,src="+homes.VolumeName+",dst="+homes.GuestRoot,
		image, "tar", "c", "-C", homes.GuestRoot, ".",
	)
	var stderr bytes.Buffer
	cmd := exec.Command(dockerBin, args...)
	cmd.Stdout = w
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return dockerError(err, stderr.String())
	}
	return nil
}

// RestoreVolume validates a whole-volume backup in staging and publishes
// only IDs that do not already exist.
func RestoreVolume(image string, r io.Reader) error {
	if err := checkAllWritableStates(); err != nil {
		return err
	}
	if err := RequireLocalImage(image); err != nil {
		return err
	}
	if err := ensureHomeVolume(); err != nil {
		return err
	}
	if err := initHomeRoot(image); err != nil {
		return err
	}
	_, err := runHomeHelper(image, nil, []string{GuestExecBin, "--home-restore", homes.GuestRoot}, r)
	return err
}

func checkAllWritableStates() error {
	files, err := filepath.Glob(filepath.Join(paths.StateDir(), "environments", "*.json"))
	if err != nil {
		return err
	}
	for _, file := range files {
		if err := CheckWritable(strings.TrimSuffix(filepath.Base(file), ".json")); err != nil {
			return err
		}
	}
	return nil
}
