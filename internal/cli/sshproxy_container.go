package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/dockerexec"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/session"
	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
)

// Test hooks for `ssh-proxy --container`.
var (
	sshProxyInspect        = inspectSSHTarget
	sshProxyServeContainer = serveContainer
)

const sshProxyContainerUsage = "usage: agentbox ssh-proxy --container <container name or ID> [--user USER]"

// sshTarget is a container ssh-proxy serves with the generic executor.
type sshTarget struct {
	ID, Name string
	Running  bool
}

var errNoSuchContainer = errors.New("no such container")

// cmdSSHProxyContainer implements the internal `agentbox ssh-proxy
// --container <name|ID> [--user USER]`: the SSH server of ssh-proxy with
// sessions run in an arbitrary container through the generic docker exec
// executor (docs/plans/261221-remote.md §3.1). Unlike the workspace entry
// it neither starts the container nor registers an exec lock in a run
// directory; the connection is recorded under the host state directory
// (§3.5) instead. The handshake and stdout contract are the same.
func cmdSSHProxyContainer(args []string, stdout, stderr io.Writer) int {
	execID := session.NewExecID()
	fail := func(target string, r *sshProxyRefusal) int {
		cat := "agentbox"
		_ = logging.Append(logging.Event{Event: "reject", CLI: "ssh", Mode: "container", Reason: "ssh-proxy", Container: target, ExecID: execID, Error: r.Error(), ErrorCategory: &cat})
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %s\n", r.msg)
		_ = sshbridge.WriteHandshake(stdout, sshbridge.Fail(r.code, r.msg))
		return r.exit
	}
	target, user, ok := parseSSHProxyContainerArgs(args)
	if !ok {
		return fail("", refuse(sshbridge.CodeInternal, 2, "%s", sshProxyContainerUsage))
	}
	adoptLoginPATH()
	t, err := sshProxyInspect(target)
	switch {
	case errors.Is(err, errNoSuchContainer):
		return fail(target, refuse(sshbridge.CodeInternal, 1, "no container %s on this host", target))
	case err != nil:
		return fail(target, refuse(sshbridge.CodeInternal, 1, "cannot inspect container %s: %v", target, err))
	case !t.Running:
		return fail(target, refuse(sshbridge.CodeInternal, 1, "container %s is not running; ask the user to start it", target))
	}
	remove, err := sshbridge.RegisterRemoteInbound(sshbridge.RemoteInbound{
		ID:      execID,
		PID:     os.Getpid(),
		Kind:    "container",
		Target:  t.Name,
		Peer:    sshbridge.PeerFromSSHConnection(os.Getenv("SSH_CONNECTION")),
		Started: time.Now().UTC(),
	})
	if err != nil {
		return fail(target, refuse(sshbridge.CodeInternal, 1, "cannot record the inbound session: %v", err))
	}
	defer remove()

	// From here on stdout belongs to the byte stream.
	if err := sshbridge.WriteHandshake(stdout, sshbridge.OK(execID)); err != nil {
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %v\n", err)
		return 1
	}
	start := time.Now()
	code, err := sshProxyServeContainer(t, user, sshProxyStdin, stdout, stderr)
	event := logging.Event{Event: "session", CLI: "ssh", Mode: "container", Reason: "ssh-proxy", Container: t.Name, ExecID: execID, DurationMs: time.Since(start).Milliseconds()}
	if err != nil {
		cat := session.ExecErrorCategory(err)
		event.ErrorCategory = &cat
		event.Error = err.Error()
	} else {
		event.ExitCode = &code
	}
	_ = logging.Append(event)
	if err != nil {
		fmt.Fprintf(stderr, "agentbox: ssh-proxy: %v\n", err)
		return session.ForwardExit(err)
	}
	return code
}

// parseSSHProxyContainerArgs accepts TARGET [--user USER] in either
// order. Values are passed to docker as separate arguments; the charset
// check only keeps option-looking or odd values out.
func parseSSHProxyContainerArgs(args []string) (target, user string, ok bool) {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--user":
			if i+1 >= len(args) || user != "" || !validSSHTargetToken(args[i+1], ":") {
				return "", "", false
			}
			user = args[i+1]
			i++
		case target == "" && validSSHTargetToken(a, ""):
			target = a
		default:
			return "", "", false
		}
	}
	return target, user, target != ""
}

// validSSHTargetToken accepts Docker container names and IDs (and, with
// extra ":", user[:group]): [A-Za-z0-9][A-Za-z0-9_.-]*, at most 128 bytes.
func validSSHTargetToken(s, extra string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && (r == '_' || r == '.' || r == '-' || strings.ContainsRune(extra, r)):
		default:
			return false
		}
	}
	return true
}

// inspectSSHTarget resolves a container name or ID with docker inspect.
func inspectSSHTarget(target string) (sshTarget, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, sshProxyDocker, "inspect", "--type", "container", "--format", "{{.Id}}|{{.Name}}|{{.State.Running}}", "--", target)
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
	return parseSSHTargetInspect(out.String())
}

func parseSSHTargetInspect(s string) (sshTarget, error) {
	f := strings.Split(strings.TrimSpace(s), "|")
	if len(f) != 3 || f[0] == "" {
		return sshTarget{}, fmt.Errorf("unexpected docker inspect output %q", strings.TrimSpace(s))
	}
	return sshTarget{ID: f[0], Name: strings.TrimPrefix(f[1], "/"), Running: f[2] == "true"}, nil
}

// serveContainer runs the SSH server on stdio with the generic executor.
func serveContainer(t sshTarget, user string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	ex := &dockerexec.Generic{Docker: sshProxyDocker, Container: t.ID, Name: t.Name, User: user, Log: stderr}
	return serveSSH(ex, stdin, stdout, stderr)
}
