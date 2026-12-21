package dockerexec

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/sshd"
)

// Generic runs sessions in any container that has /bin/sh
// (docs/plans/261221-remote.md §3.1). Every session is wrapped so its
// first output line is the container-side pid, which docker exec makes
// the leader of a new session (pid = pgid = sid); hangups signal that
// session by scanning /proc in the container, because the docker client
// dying leaves the program running and process groups miss PTY jobs.
type Generic struct {
	// Docker is the docker CLI; "" means "docker".
	Docker string
	// Container is the target's name or ID.
	Container string
	// Name is how messages name the target; "" means Container.
	Name string
	// User is passed as docker exec -u; "" keeps the container's USER.
	User string
	// Grace is how long a hung-up session gets between SIGHUP and
	// SIGKILL; zero means 2 s.
	Grace time.Duration
	// Log receives diagnostics.
	Log io.Writer
}

var _ sshd.Executor = (*Generic)(nil)

// Wrapper scripts, run as `sh -c SCRIPT agentbox [ARG]`.
const (
	// execScript runs the exec request's command string.
	execScript = `echo $$; exec sh -c "$1"`
	// shellScript runs the user's login shell from /etc/passwd, /bin/sh
	// when none is usable.
	shellScript = `echo $$
uid=
while read -r k v _; do if [ "$k" = Uid: ]; then uid=$v; break; fi; done 2>/dev/null </proc/self/status
s=
if [ -n "$uid" ] && [ -r /etc/passwd ]; then
  while IFS=: read -r _ _ u _ _ _ x; do if [ "$u" = "$uid" ]; then s=$x; break; fi; done </etc/passwd
fi
case ${s##*/} in ''|nologin|false) s=/bin/sh;; esac
[ -x "$s" ] || s=/bin/sh
SHELL=$s; export SHELL
exec "$s" -l`
	// sftpScript runs the first sftp-server found, or reports none.
	sftpScript = `for p in ` + sftpServerPaths + ` "$(command -v sftp-server 2>/dev/null)"; do
  if [ -n "$p" ] && [ -x "$p" ]; then echo $$; exec "$p"; fi
done
echo ` + noSFTPMarker + `; exit 127`
	sftpServerPaths = "/usr/lib/openssh/sftp-server /usr/libexec/sftp-server /usr/libexec/openssh/sftp-server /usr/lib/ssh/sftp-server"
	noSFTPMarker    = "agentbox:no-sftp-server"

	// scanScript sends signal $1 to every process whose session ID is
	// one of $2...: the session leader's pid. kill is the shell builtin
	// (debian-slim has no kill binary) and the only form dash, ash and
	// busybox all accept is `kill -SIG PID`.
	scanScript = `sig=$1; shift; s=" $* "
for d in /proc/[0-9]*; do
  read -r l 2>/dev/null <"$d/stat" || continue
  set -- ${l##*) }
  case $s in *" $4 "*) kill -"$sig" "${d#/proc/}" 2>/dev/null;; esac
done; :`
	// groupSignalScript signals one session's process group.
	groupSignalScript = `kill -"$1" -"$2"`
)

func (g *Generic) docker() string {
	if g.Docker == "" {
		return "docker"
	}
	return g.Docker
}

func (g *Generic) grace() time.Duration {
	if g.Grace > 0 {
		return g.Grace
	}
	return 2 * time.Second
}

// args builds the docker exec argument list for req.
func (g *Generic) args(req sshd.Request) []string {
	a := []string{"exec", "-i"}
	if req.PTY != nil {
		a = append(a, "-t")
	}
	if g.User != "" {
		a = append(a, "-u", g.User)
	}
	if req.Subsystem == "" {
		for _, kv := range sessionEnv(req) {
			a = append(a, "-e", kv[0]+"="+kv[1])
		}
		if req.PTY != nil && req.PTY.Term != "" {
			a = append(a, "-e", "TERM="+req.PTY.Term)
		}
	}
	a = append(a, g.Container, "sh", "-c")
	switch {
	case req.Subsystem != "":
		return append(a, sftpScript, "agentbox")
	case req.Shell():
		return append(a, shellScript, "agentbox")
	}
	return append(a, execScript, "agentbox", req.Command)
}

// Start implements sshd.Executor.
func (g *Generic) Start(_ context.Context, req sshd.Request) (sshd.Process, error) {
	if req.Subsystem != "" && req.Subsystem != "sftp" {
		return nil, &StartError{Msg: "agentbox: unsupported subsystem " + req.Subsystem, Code: 1}
	}
	p, err := startClient(g.docker(), g.args(req), req.PTY)
	if err != nil {
		return nil, err
	}
	out := bufio.NewReader(p.stdout)
	line, _ := out.ReadString('\n')
	pid, ok := parsePIDLine(line)
	if !ok {
		// The wrapper never ran (or found no sftp-server): collect what
		// docker or the wrapper said and explain.
		var rest []byte
		if p.stderr != nil {
			rest, _ = io.ReadAll(io.LimitReader(p.stderr, 64<<10))
		} else {
			rest, _ = io.ReadAll(io.LimitReader(out, 64<<10))
		}
		_, _ = io.Copy(io.Discard, out)
		st := p.Wait()
		name := g.Name
		if name == "" {
			name = g.Container
		}
		return nil, startFailure(name, line, string(rest), st.Code)
	}
	p.stdout = out
	p.pid = pid
	p.hangup = func() { g.end([]*proc{p}) }
	p.signal = func(name string) error {
		if !validSignal(name) {
			return fmt.Errorf("unsupported signal %q", name)
		}
		_, err := control(g.docker(), "exec", "-u", "0", g.Container, "sh", "-c", groupSignalScript, "agentbox", name, strconv.Itoa(pid))
		return err
	}
	return p, nil
}

// Disconnect implements sshd.Executor: SIGHUP every running session,
// SIGKILL what is left after the grace period.
func (g *Generic) Disconnect(running []sshd.Process) {
	var ps []*proc
	for _, rp := range running {
		if p, ok := rp.(*proc); ok {
			ps = append(ps, p)
		}
	}
	if len(ps) == 0 {
		return
	}
	var once sync.Once
	end := func() { g.end(ps) }
	for _, p := range ps {
		p.hangupOnce.Do(func() { once.Do(end) })
	}
}

// end runs the hangup sequence for ps and releases their clients.
func (g *Generic) end(ps []*proc) {
	var sids []string
	for _, p := range ps {
		if p.pid > 1 {
			sids = append(sids, strconv.Itoa(p.pid))
		} else if p.stdin != nil {
			_ = p.stdin.Close() // sftp: ends on EOF
		}
	}
	if len(sids) > 0 {
		g.scan("HUP", sids)
		deadline := time.After(g.grace())
	wait:
		for _, p := range ps {
			select {
			case <-p.done:
			case <-deadline:
				break wait
			}
		}
		// Processes of the session outlive its leader: always follow
		// up, as OpenSSH's hangup would not reach them either.
		g.scan("KILL", sids)
	}
	var wg sync.WaitGroup
	for _, p := range ps {
		wg.Add(1)
		go func() { defer wg.Done(); p.release() }()
	}
	wg.Wait()
}

func (g *Generic) scan(sig string, sids []string) {
	args := append([]string{"exec", "-u", "0", g.Container, "sh", "-c", scanScript, "agentbox", sig}, sids...)
	if _, err := control(g.docker(), args...); err != nil {
		logf(g.Log, "agentbox: ssh-proxy: %s to sessions %s: %v", sig, strings.Join(sids, " "), err)
	}
}

// parsePIDLine reads the wrapper's first line (with a trailing \r\n under
// a pty).
func parsePIDLine(line string) (int, bool) {
	s := strings.TrimRight(line, "\r\n")
	if s == "" || len(s) > 10 || strings.Trim(s, "0123456789") != "" || !strings.HasSuffix(line, "\n") {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil && n > 1
}

// startFailure explains a session whose wrapper did not report a pid.
func startFailure(container, first, rest string, code int) *StartError {
	text := strings.TrimSpace(first + rest)
	if strings.TrimRight(first, "\r\n") == noSFTPMarker {
		return &StartError{Code: 127, Msg: fmt.Sprintf("agentbox: container %s has no sftp-server (looked in %s and PATH); install the OpenSSH sftp server package in it, or copy files with ssh and a command (rsync, tar, cat)", container, strings.ReplaceAll(sftpServerPaths, " ", ", "))}
	}
	low := strings.ToLower(text)
	switch {
	case strings.Contains(low, "oci runtime exec failed") && strings.Contains(low, "sh"),
		strings.Contains(low, `exec: "sh": executable file not found`):
		return &StartError{Code: 127, Msg: fmt.Sprintf("agentbox: container %s has no /bin/sh; agentbox needs it to run commands there (distroless and scratch images are not supported)", container)}
	case strings.Contains(low, "is not running"):
		return &StartError{Code: 1, Msg: fmt.Sprintf("agentbox: container %s is not running; ask the user to start it", container)}
	case strings.Contains(low, "no such container"):
		return &StartError{Code: 1, Msg: fmt.Sprintf("agentbox: container %s does not exist", container)}
	}
	if code == 0 {
		code = 1
	}
	msg := firstLine(text)
	if msg == "" {
		msg = fmt.Sprintf("docker exec exited with %d", code)
	}
	return &StartError{Code: code, Msg: fmt.Sprintf("agentbox: cannot start a session in container %s: %s", container, msg)}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func validSignal(name string) bool {
	switch name {
	case "ABRT", "ALRM", "FPE", "HUP", "ILL", "INT", "KILL", "PIPE", "QUIT", "SEGV", "TERM", "USR1", "USR2":
		return true
	}
	return false
}

// probeScript reports the sftp-server sessions would run, then a marker.
const probeScript = `for p in ` + sftpServerPaths + ` "$(command -v sftp-server 2>/dev/null)"; do
  if [ -n "$p" ] && [ -x "$p" ]; then echo "sftp=$p"; break; fi
done
echo ` + probeMarker
const probeMarker = "agentbox:probe-ok"

// ProbeResult is what Probe found in the container.
type ProbeResult struct {
	// SFTPServer is the sftp-server path sessions would run, "" for none.
	SFTPServer string
}

// Probe checks, without starting a session, that the container runs
// /bin/sh as g.User and finds the sftp-server an sftp session would run.
// Errors are *StartError with the message a session would show.
func (g *Generic) Probe(ctx context.Context) (ProbeResult, error) {
	args := []string{"exec"}
	if g.User != "" {
		args = append(args, "-u", g.User)
	}
	args = append(args, g.Container, "sh", "-c", probeScript)
	cmd := exec.CommandContext(ctx, g.docker(), args...)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var r ProbeResult
	ok := false
	for _, line := range strings.Split(out.String(), "\n") {
		line = strings.TrimSpace(line)
		if v, found := strings.CutPrefix(line, "sftp="); found {
			r.SFTPServer = v
		}
		ok = ok || line == probeMarker
	}
	if ok {
		return r, nil
	}
	if ctx.Err() != nil {
		return r, ctx.Err()
	}
	code := 1
	if ee, isExit := err.(*exec.ExitError); isExit {
		code = ee.ExitCode()
	}
	name := g.Name
	if name == "" {
		name = g.Container
	}
	return r, startFailure(name, "", errb.String(), code)
}
