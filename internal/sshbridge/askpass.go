package sshbridge

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// AskpassVerb is the hidden command ssh runs (through the AskpassScript
// wrapper) as SSH_ASKPASS while an agentbox-managed master authenticates
// with a password.
const AskpassVerb = "__ssh-askpass"

// askpassSocketEnv names the 0600 unix socket the askpass child asks for
// the password. Only the path travels in the environment; the password
// stays in the memory of the process establishing the master. An
// inherited fd is not an option: ssh closes fds >= 3 at startup.
const askpassSocketEnv = "AGENTBOX_SSH_ASKPASS_SOCKET"

// askpassPromptRE matches, after trailing whitespace is removed, the
// prompts of the password method ("alice@host's password:") and of PAM
// keyboard-interactive ("(alice@host) Password:"). Anything else (a TOTP
// "Verification code:", "Enter passphrase for key", a host key yes/no
// question) is declined, so ssh fails at once instead of hanging.
var askpassPromptRE = regexp.MustCompile(`(?i)^(\(\S+@\S+\) Password|\S+@\S+'s password):$`)

// AskpassAnswers reports whether askpass answers prompt. promptKind is
// SSH_ASKPASS_PROMPT, which ssh sets ("confirm", "none") for anything
// that is not a secret request; only an empty value is answered.
func AskpassAnswers(prompt, promptKind string) bool {
	if promptKind != "" {
		return false
	}
	return askpassPromptRE.MatchString(strings.TrimRightFunc(prompt, unicode.IsSpace))
}

const (
	askpassHello   = "agentbox-askpass 1 "
	askpassTimeout = 5 * time.Second
)

// RunAskpass is `agentbox __ssh-askpass PROMPT`: it prints the password
// of the master being established and exits 0, or exits 1 without output
// for any prompt it does not answer. The askpass server answers once per
// ssh process (identified by this process's parent), so a wrong password
// is submitted at most once even when the server offers both password
// and keyboard-interactive.
func RunAskpass(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || !AskpassAnswers(args[0], os.Getenv("SSH_ASKPASS_PROMPT")) {
		fmt.Fprintln(stderr, "agentbox: ssh askpass: not answering this prompt (agentbox only answers the password prompt once)")
		return 1
	}
	sock := os.Getenv(askpassSocketEnv)
	if sock == "" {
		fmt.Fprintln(stderr, "agentbox: ssh askpass: not running under an agentbox-managed ssh")
		return 1
	}
	pw, err := askpassFetch(sock, os.Getppid())
	if err != nil {
		fmt.Fprintln(stderr, "agentbox: ssh askpass: "+err.Error())
		return 1
	}
	if _, err := io.WriteString(stdout, pw+"\n"); err != nil {
		return 1
	}
	return 0
}

// askpassFetch asks the server at sock for the password on behalf of the
// ssh process ppid.
func askpassFetch(sock string, ppid int) (string, error) {
	c, err := net.DialTimeout("unix", sock, askpassTimeout)
	if err != nil {
		return "", errors.New("password source unavailable")
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * askpassTimeout))
	if _, err := fmt.Fprintf(c, "%s%d\n", askpassHello, ppid); err != nil {
		return "", errors.New("password source unavailable")
	}
	line, err := bufio.NewReader(io.LimitReader(c, 64<<10)).ReadString('\n')
	if err != nil {
		return "", errors.New("password source unavailable")
	}
	line = strings.TrimSuffix(line, "\n")
	if pw, ok := strings.CutPrefix(line, "ok "); ok {
		return pw, nil
	}
	return "", errors.New("declined: " + SanitizeLine(strings.TrimPrefix(line, "no "), 200))
}

// askpassServer hands the password to the askpass child of one ssh
// process, once.
type askpassServer struct {
	ln       *net.UnixListener
	password string

	pidOnce sync.Once
	pidSet  chan struct{}
	pid     int

	mu       sync.Mutex
	answered map[int]bool
	requests int
	wg       sync.WaitGroup
}

// startAskpassServer listens on path, which must be inside a directory
// only this user can enter (the control socket directory is 0700); the
// socket itself is made 0600 as well.
func startAskpassServer(path, password string) (*askpassServer, error) {
	_ = os.Remove(path)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	ln.SetUnlinkOnClose(true)
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	s := &askpassServer{ln: ln, password: password, pidSet: make(chan struct{}), answered: map[int]bool{}}
	s.wg.Add(1)
	go s.serve()
	return s, nil
}

// setPID names the only ssh process whose askpass child is answered.
func (s *askpassServer) setPID(pid int) {
	s.pidOnce.Do(func() { s.pid = pid; close(s.pidSet) })
}

// Close stops serving and removes the socket.
func (s *askpassServer) Close() {
	s.setPID(-1)
	s.ln.Close()
	s.wg.Wait()
}

// stats returns how many askpass requests arrived and how many were answered.
func (s *askpassServer) stats() (requests, answered int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests, len(s.answered)
}

func (s *askpassServer) serve() {
	defer s.wg.Done()
	for {
		c, err := s.ln.AcceptUnix()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(2 * askpassTimeout))
			fmt.Fprint(c, s.answer(c)+"\n")
		}()
	}
}

func (s *askpassServer) answer(c net.Conn) string {
	line, err := bufio.NewReader(io.LimitReader(c, 256)).ReadString('\n')
	if err != nil {
		return "no bad request"
	}
	rest, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), askpassHello)
	ppid, err := strconv.Atoi(rest)
	if !ok || err != nil || ppid <= 0 {
		return "no bad request"
	}
	select {
	case <-s.pidSet:
	case <-time.After(askpassTimeout):
		return "no ssh process not registered"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	if ppid != s.pid {
		return "no not the agentbox-managed ssh process"
	}
	if s.answered[ppid] {
		return "no password already supplied once"
	}
	s.answered[ppid] = true
	return "ok " + s.password
}
