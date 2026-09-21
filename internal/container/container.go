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
	"io/fs"
	"os/exec"
	"strings"
)

// Labels applied at docker create; agentbox.workspace-id is the discovery
// key (design 02 §4).
const (
	LabelManaged     = "agentbox.managed"
	LabelSchema      = "agentbox.schema"
	LabelWorkspace   = "agentbox.workspace"
	LabelWorkspaceID = "agentbox.workspace-id"
	LabelProject     = "agentbox.project"
	LabelProfile     = "agentbox.profile"
	LabelImage       = "agentbox.image"
	LabelImageDigest = "agentbox.image-digest"
	LabelCreatedBy   = "agentbox.created-by"
)

// dockerBin names the docker CLI; tests point it at a stub.
var dockerBin = "docker"

// Info is one agentbox container discovered via docker inspect.
type Info struct {
	ID     string
	Name   string
	Image  string
	State  string // created | running | exited | ...
	Labels map[string]string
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
	ID     string `json:"Id"`
	Name   string `json:"Name"` // docker reports names with a leading "/"
	State  struct {
		Status string `json:"Status"`
	} `json:"State"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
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
			ID:     c.ID,
			Name:   strings.TrimPrefix(c.Name, "/"),
			Image:  c.Config.Image,
			State:  c.State.Status,
			Labels: labels,
		})
	}
	return infos, nil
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

// dockerError normalizes docker CLI failures: a missing binary reports
// "docker not found"; a non-zero exit carries stderr's first lines.
func dockerError(err error, stderr string) error {
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return errors.New("docker CLI not found in PATH")
	}
	if msg := strings.TrimSpace(stderr); msg != "" {
		return fmt.Errorf("docker: %s", msg)
	}
	return fmt.Errorf("docker: %w", err)
}

// TODO(dev-order 3): docker create/start with the flags from design 02 §6,
// image presence check, pull with stderr progress.
