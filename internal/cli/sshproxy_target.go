package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// minContainerIDLen is the shortest container ID prefix a target may use:
// shorter hex strings too easily match an unintended container.
const minContainerIDLen = 12

// proxyTarget is a resolved ssh-proxy target: a managed workspace (ws)
// or another container.
type proxyTarget struct {
	ws    bool
	root  string
	entry workspace.Entry
	c     sshTarget
}

// sshTarget is a container ssh-proxy serves with the generic executor.
type sshTarget struct {
	ID, Name string
	Running  bool
	// Workspace and WorkspaceID are the agentbox labels of a workspace
	// container ("" otherwise).
	Workspace, WorkspaceID string
	NetworkMode, PidMode   string
	Privileged             bool
	Mounts                 []targetMount
}

type targetMount struct {
	Type, Source, Destination string
}

var errNoSuchContainer = errors.New("no such container")

// wsContainerNameRE matches agentbox workspace container names:
// <project>-<12 hex workspace ID>, with -new for a replacement candidate.
var wsContainerNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*-([0-9a-f]{12})(-new)?$`)

// resolveProxyTarget applies the target order of
// docs/plans/261221-remote.md §2:
//
//  1. "/..." or "~...": a workspace path;
//  2. equal to a workspace ID as `agentbox list` shows it (12 hex digits)
//     or in full: that workspace;
//  3. otherwise a Docker container name or ID (at least 12 characters);
//     a container with agentbox workspace labels is its workspace;
//  4. nothing found: an error, with a hint to use the workspace path when
//     the value looks like a workspace container name.
func resolveProxyTarget(arg string) (proxyTarget, *sshProxyRefusal) {
	if strings.HasPrefix(arg, "/") || strings.HasPrefix(arg, "~") {
		root, e, ref := resolveSSHWorkspace(arg)
		return proxyTarget{ws: true, root: root, entry: e}, ref
	}
	entries, err := workspace.Entries()
	if err != nil {
		return proxyTarget{}, refuse(sshbridge.CodeInternal, 1, "cannot read workspace state: %v", err)
	}
	if root, ok := workspaceByListID(entries, arg); ok {
		return proxyTarget{ws: true, root: root, entry: entries[root]}, nil
	}
	c, err := sshProxyInspect(arg)
	if err == nil && c.Name != arg && !strings.HasPrefix(c.ID, strings.ToLower(arg)) {
		err = errNoSuchContainer // docker matched something we do not accept
	}
	if err == nil && c.Name != arg && len(arg) < minContainerIDLen {
		return proxyTarget{}, refuse(sshbridge.CodeNoWorkspace, 1, "%s is a short container ID prefix; use the container name or at least %d ID characters", arg, minContainerIDLen)
	}
	switch {
	case errors.Is(err, errNoSuchContainer):
		return proxyTarget{}, targetNotFound(arg, entries)
	case err != nil:
		return proxyTarget{}, refuse(sshbridge.CodeInternal, 1, "cannot inspect container %s: %v", arg, err)
	}
	if c.Workspace == "" {
		return proxyTarget{c: c}, nil
	}
	root, e, ref := resolveSSHWorkspace(c.Workspace)
	if ref != nil {
		return proxyTarget{}, ref
	}
	if c.WorkspaceID != "" && c.WorkspaceID != workspace.ID(root, e.Profile) {
		return proxyTarget{}, refuse(sshbridge.CodeNoWorkspace, 1, "container %s belongs to workspace %s under another profile than the managed one; use target = %q", c.Name, root, root)
	}
	return proxyTarget{ws: true, root: root, entry: e}, nil
}

// workspaceByListID finds the managed workspace whose ID, as listed (12
// hex digits) or in full, equals arg.
func workspaceByListID(entries map[string]workspace.Entry, arg string) (string, bool) {
	id := strings.ToLower(arg)
	if len(id) != minContainerIDLen && len(id) != 64 {
		return "", false
	}
	for root, e := range entries {
		full := workspace.ID(root, e.Profile)
		if full == id || full[:minContainerIDLen] == id {
			return root, true
		}
	}
	return "", false
}

func targetNotFound(arg string, entries map[string]workspace.Entry) *sshProxyRefusal {
	if m := wsContainerNameRE.FindStringSubmatch(arg); m != nil {
		var roots []string
		for root, e := range entries {
			if workspace.ShortID(root, e.Profile) == m[1] {
				roots = append(roots, root)
			}
		}
		sort.Strings(roots)
		if len(roots) == 1 {
			return refuse(sshbridge.CodeNoWorkspace, 1, "container %s does not exist; it is the container of workspace %s, so set target = %q (the workspace is started on demand)", arg, roots[0], roots[0])
		}
		return refuse(sshbridge.CodeNoWorkspace, 1, "no container %s on this host; it looks like an agentbox workspace container name: set target to the workspace path, which starts the workspace on demand", arg)
	}
	return refuse(sshbridge.CodeNoWorkspace, 1, "no workspace or container %s on this host (see agentbox list, docker ps -a)", arg)
}

// inspectSSHTarget resolves a container name or ID with docker inspect.
func inspectSSHTarget(target string) (sshTarget, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, sshProxyDocker, "inspect", "--type", "container", "--", target)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return sshTarget{}, errors.New("docker CLI not found")
		}
		if strings.Contains(strings.ToLower(errb.String()), "no such") {
			return sshTarget{}, errNoSuchContainer
		}
		return sshTarget{}, fmt.Errorf("%v: %s", err, strings.TrimSpace(errb.String()))
	}
	return parseSSHTargetInspect(out.Bytes())
}

func parseSSHTargetInspect(data []byte) (sshTarget, error) {
	var v []struct {
		ID     string `json:"Id"`
		Name   string
		Config struct {
			Labels map[string]string
		}
		State struct {
			Running bool
		}
		HostConfig struct {
			NetworkMode string
			PidMode     string
			Privileged  bool
		}
		Mounts []targetMount
	}
	if err := json.Unmarshal(data, &v); err != nil || len(v) != 1 || v[0].ID == "" {
		return sshTarget{}, errors.New("unexpected docker inspect output")
	}
	i := v[0]
	return sshTarget{
		ID: i.ID, Name: strings.TrimPrefix(i.Name, "/"), Running: i.State.Running,
		Workspace: i.Config.Labels[container.LabelWorkspace], WorkspaceID: i.Config.Labels[container.LabelWorkspaceID],
		NetworkMode: i.HostConfig.NetworkMode, PidMode: i.HostConfig.PidMode, Privileged: i.HostConfig.Privileged,
		Mounts: i.Mounts,
	}, nil
}

// targetWarnings lists what makes a container target a way onto the host
// (docs/plans/261221-remote.md §1): reported, never refused.
func targetWarnings(t sshTarget) []string {
	var w []string
	if t.Privileged {
		w = append(w, "runs --privileged (full access to host devices and kernel)")
	}
	if t.PidMode == "host" {
		w = append(w, "shares the host PID namespace")
	}
	if t.NetworkMode == "host" {
		w = append(w, "shares the host network namespace")
	}
	var sock bool
	var binds []string
	for _, m := range t.Mounts {
		if strings.HasSuffix(m.Source, "docker.sock") || strings.HasSuffix(m.Destination, "docker.sock") {
			sock = true
			continue
		}
		if m.Type == "bind" {
			binds = append(binds, m.Source)
		}
	}
	if sock {
		w = append(w, "mounts the Docker socket (controls the host's Docker)")
	}
	if len(binds) > 0 {
		sort.Strings(binds)
		more := ""
		if len(binds) > 3 {
			more = fmt.Sprintf(" and %d more", len(binds)-3)
			binds = binds[:3]
		}
		w = append(w, "mounts host paths "+strings.Join(binds, ", ")+more)
	}
	return w
}
