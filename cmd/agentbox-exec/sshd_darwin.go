package main

import (
	"fmt"
	"os"
)

func sshdUnsupported(flag string) int {
	fmt.Fprintf(os.Stderr, "agentbox-exec: %s requires Linux\n", flag)
	return 90
}

func sshdSession([]string) int        { return sshdUnsupported("--sshd-session") }
func sshdHangup(string, []string) int { return sshdUnsupported("--sshd-hangup") }
func sshdSignal(string, string) int   { return sshdUnsupported("--sshd-signal") }
func sftpServer() int                 { return sshdUnsupported("--sftp-server") }
func sshdSessions(string) bool        { return false }
