package sshbridge

import (
	"context"
	"errors"
	"regexp"
	"strconv"
)

// MasterStatus reports whether the agentbox-managed master for (d, a)
// answers `-O check` on its socket, without establishing anything.
func MasterStatus(ctx context.Context, d Dest, a Auth) (socket string, alive bool, err error) {
	sock, err := ControlPath(d, a)
	if err != nil {
		return "", false, err
	}
	return sock, masterAlive(ctx, d, sock), nil
}

var openSSHVersionRE = regexp.MustCompile(`OpenSSH_(\d+)\.(\d+)`)

// OpenSSHVersion runs `ssh -V` and returns the client's major and minor
// version.
func OpenSSHVersion(ctx context.Context) (major, minor int, err error) {
	res, err := runSSH(ctx, []string{sshBin, "-V"}, nil)
	if err != nil {
		return 0, 0, err
	}
	m := openSSHVersionRE.FindStringSubmatch(string(res.Stderr) + string(res.Stdout))
	if m == nil {
		return 0, 0, errors.New("ssh -V: not OpenSSH: " + SanitizeLine(string(res.Stderr), 200))
	}
	major, _ = strconv.Atoi(m[1])
	minor, _ = strconv.Atoi(m[2])
	return major, minor, nil
}

// PasswordCapable reports whether OpenSSH major.minor supports
// SSH_ASKPASS_REQUIRE=force (8.4 and later), which password entries need.
func PasswordCapable(major, minor int) bool {
	return major > 8 || (major == 8 && minor >= 4)
}
