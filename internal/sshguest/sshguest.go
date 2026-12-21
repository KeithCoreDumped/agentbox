// Package sshguest is the in-container side of SSH sessions into an
// agentbox workspace (docs/plans/261221-remote.md §3.1). The SSH server
// runs on the host (`agentbox ssh-proxy`, package sshd); each session
// channel is one `docker exec` of `agentbox-exec --sshd-session`, a
// per-session subreaper that runs the user's command with the same
// environment as a shim session and reports processes it leaves behind.
//
// The host ends sessions through two more agentbox-exec entries:
// --sshd-hangup (SIGHUP, grace, detached-process report) and
// --sshd-signal (SSH signal requests). --sftp-server serves the sftp
// subsystem in-process.
//
// Files, in the container's exec dir (the bind-mounted run dir):
//
//	<sid>.pid          "<helper pid> <command pid>", while the helper runs
//	<sid>.detached     processes left after a hangup, until merged
//	<exec-id>.detached merged report of a whole connection
//
// where <sid> is "<exec-id>.ssh<N>" so the reaper's <exec-id>.* sweep
// covers every file.
package sshguest

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// agentbox-exec entries.
const (
	SessionFlag = "--sshd-session"
	HangupFlag  = "--sshd-hangup"
	SignalFlag  = "--sshd-signal"
	SFTPFlag    = "--sftp-server"
)

// DetachedSuffix names a detached-process report.
const DetachedSuffix = ".detached"

// DetachedProcess is one entry of a .detached report.
type DetachedProcess struct {
	PID int    `json:"pid"`
	Cmd string `json:"cmd"`
}

// DetachedHint is written once after the per-process detached lines.
const DetachedHint = "agentbox: use 'setsid -f cmd' to detach on purpose; it keeps running after the connection closes"

// SessionID names session n of the connection registered as execID.
func SessionID(execID string, n int) string {
	return execID + ".ssh" + strconv.Itoa(n)
}

// sessionPrefix is what every session ID of execID starts with.
func sessionPrefix(execID string) string { return execID + ".ssh" }

// ValidID mirrors agentbox-exec's exec-ID guard: an ID must never escape
// the exec dir.
func ValidID(id string) bool {
	if id == "" || len(id) > 128 || strings.Contains(id, "..") {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// SessionSpec is the argument list of --sshd-session.
type SessionSpec struct {
	ID   string
	Term string      // TERM of a pty-req; "" without a PTY
	Env  [][2]string // client env requests, in order
	// Command is the exec request; nil runs the login shell.
	Command *string
}

// Args renders the spec after SessionFlag:
// ID [--term T] [--env K=V]... [--command CMD].
func (s SessionSpec) Args() []string {
	a := []string{s.ID}
	if s.Term != "" {
		a = append(a, "--term", s.Term)
	}
	for _, kv := range s.Env {
		a = append(a, "--env", kv[0]+"="+kv[1])
	}
	if s.Command != nil {
		a = append(a, "--command", *s.Command)
	}
	return a
}

// ParseSessionArgs is the inverse of SessionSpec.Args.
func ParseSessionArgs(args []string) (SessionSpec, error) {
	var s SessionSpec
	if len(args) == 0 || !ValidID(args[0]) {
		return s, errors.New("usage: --sshd-session ID [--term T] [--env K=V]... [--command CMD]")
	}
	s.ID = args[0]
	for i := 1; i < len(args); i += 2 {
		if i+1 >= len(args) {
			return s, fmt.Errorf("%s needs a value", args[i])
		}
		v := args[i+1]
		switch args[i] {
		case "--term":
			s.Term = v
		case "--env":
			k, val, ok := strings.Cut(v, "=")
			if !ok || k == "" {
				return s, fmt.Errorf("bad --env %q", v)
			}
			s.Env = append(s.Env, [2]string{k, val})
		case "--command":
			if s.Command != nil || i+2 != len(args) {
				return s, errors.New("--command must come last, once")
			}
			s.Command = &v
		default:
			return s, fmt.Errorf("unknown argument %q", args[i])
		}
	}
	return s, nil
}
