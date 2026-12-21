package main

import (
	"os"

	"github.com/KeithCoreDumped/agentbox/internal/sshguest"
)

// The in-container side of SSH sessions served by the host's `agentbox
// ssh-proxy` (package sshguest): one --sshd-session helper per session
// channel, --sshd-hangup and --sshd-signal to end and signal them, and
// --sftp-server for the sftp subsystem.

func sshdConfig() sshguest.Config {
	return sshguest.Config{Dir: pidDir, Env: sandboxEnv(os.Environ(), geteuid())}
}

func sshdSession(args []string) int {
	normalizeUmask()
	return sshguest.SessionMain(sshdConfig(), args)
}

func sshdHangup(execID string, sids []string) int {
	return sshguest.HangupMain(sshdConfig(), execID, sids, os.Stdout)
}

func sshdSignal(sid, name string) int { return sshguest.SignalMain(sshdConfig(), sid, name) }

func sftpServer() int {
	normalizeUmask()
	return sshguest.SFTPMain(os.Stdin, os.Stdout)
}

// sshdSessions reports whether execID names an ssh-proxy connection with
// session helpers, which --kill ends through the hangup sequence.
func sshdSessions(execID string) bool { return sshguest.HasSessions(pidDir, execID) }
