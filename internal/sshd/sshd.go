// Package sshd is the embedded SSH server behind `agentbox-exec
// --sshd-stdio`: one SSH connection carried over stdio (docker exec -i),
// reached through an outer, authenticated ssh (plan 261216-ssh-bridge
// §6.2–§6.3).
//
// The inner server authenticates nothing (only "none"), uses an ephemeral
// host key, and serves concurrent session, direct-tcpip, tcpip-forward,
// agent and X11 channels. Each session command runs under a per-session
// subreaper (SessionMain, re-executed through Options.SessionHelper) so
// processes that outlive the command can be attributed and reported.
package sshd

import (
	"io"
	"time"
)

// Options configures Serve.
type Options struct {
	// Env is the base environment of every session (client env
	// requests and SSH_* variables are layered on top). Nil means
	// os.Environ().
	Env []string
	// Dir is the working directory of shell/exec sessions; "" keeps
	// the process cwd.
	Dir string
	// SessionHelper is the argv prefix that starts the per-session
	// subreaper (SessionMain); the command's path, argv[0] and
	// arguments are appended. Required for shell/exec.
	SessionHelper []string
	// Reap makes Serve reap every child, including orphans reparented
	// to it. Set it only when the process is a child subreaper and owns
	// all child waits (it steals wait statuses from os/exec).
	Reap bool
	// ExecID and DetachedDir name the file <DetachedDir>/<ExecID>.detached
	// that lists processes left running after a disconnect. Empty
	// ExecID or DetachedDir disables the file.
	ExecID      string
	DetachedDir string
	// Log receives diagnostics (never environment values). Nil
	// discards them.
	Log io.Writer
	// Grace is how long a disconnect waits after SIGHUP before
	// treating survivors as detached. Zero means 2s.
	Grace time.Duration
}

// DetachedProcess is one entry of the .detached file.
type DetachedProcess struct {
	PID int    `json:"pid"`
	Cmd string `json:"cmd"`
}

// DetachedHint is written once after the per-process detached lines.
const DetachedHint = "agentbox: use 'setsid -f cmd' to detach on purpose; it keeps running after the connection closes"
