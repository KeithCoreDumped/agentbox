package sshbridge

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Sentinels around the login shell's PATH; rc files may print anything else.
const (
	loginPathBegin = "__AGENTBOX_LOGIN_PATH_BEGIN__"
	loginPathEnd   = "__AGENTBOX_LOGIN_PATH_END__"
)

// loginPathScript works under sh, bash, zsh, fish and csh: printenv avoids
// shell-specific PATH syntax (fish and csh keep PATH as a list).
const loginPathScript = "echo " + loginPathBegin + "; printenv PATH; echo " + loginPathEnd

// loginPathTimeout bounds a login shell whose rc files hang or prompt.
var loginPathTimeout = 5 * time.Second

// LoginPATH returns the PATH of the user's login shell ($SHELL -lc, stdin
// closed, killed with its process group after loginPathTimeout), or "" when
// shell is empty or the shell fails. sshd runs a remote command through a
// non-login, non-interactive shell, whose PATH usually lacks directories
// that ~/.profile adds (~/.local/bin for uv and agentbox itself).
func LoginPATH(shell string) string {
	if !filepath.IsAbs(shell) {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), loginPathTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-lc", loginPathScript)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	cmd.Stdout = &out // stdin and stderr stay /dev/null
	if err := cmd.Run(); err != nil {
		return ""
	}
	_, rest, ok := strings.Cut(out.String(), loginPathBegin+"\n")
	if !ok {
		return ""
	}
	path, _, ok := strings.Cut(rest, "\n"+loginPathEnd)
	if !ok {
		return ""
	}
	return strings.TrimSpace(path)
}

// MergePATH lists the login PATH directories first, then the directories
// of current that it lacks, each once. Empty and relative entries are
// dropped: they would resolve against the working directory.
func MergePATH(login, current string) string {
	seen := map[string]bool{}
	var dirs []string
	for _, list := range []string{login, current} {
		for _, d := range filepath.SplitList(list) {
			if !filepath.IsAbs(d) || seen[d] {
				continue
			}
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	return strings.Join(dirs, string(filepath.ListSeparator))
}
