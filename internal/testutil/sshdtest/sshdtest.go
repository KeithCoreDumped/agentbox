// Package sshdtest runs a throwaway OpenSSH server in a Docker container
// for integration tests (gated by ABX_SSH_TEST=1). Only tests import it.
//
// Isolation: HOME, XDG_STATE_HOME, SSH_AUTH_SOCK and DISPLAY are replaced
// for the test, every ssh must use ConfigFile (-F), which pins known_hosts
// to the temporary directory, and the real user's ~/.ssh/known_hosts is
// compared before and after. ssh resolves "~" from the password database,
// not $HOME, so -F (which also skips /etc/ssh/ssh_config) is what keeps
// the user's ~/.ssh out. The container is named abx-test-sshd-*, labelled
// agentbox.experiment=261221 and removed at cleanup with the temporary
// directory and its private key.
package sshdtest

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	image = "abx-test-sshd:261221"
	label = "agentbox.experiment=261221"
)

const dockerfile = `FROM alpine:3.20
RUN apk add --no-cache openssh-server-pam openssh-keygen openssh-sftp-server linux-pam socat
`

// LoopbackPort is a service inside the container that listens on
// 127.0.0.1 only and answers every connection with LoopbackGreeting.
const (
	LoopbackPort     = 7777
	LoopbackGreeting = "hello-from-remote-loopback"
)

// setup runs in the container: a password user (alice), a key user (bob),
// PAM so that both password and keyboard-interactive are offered on port
// 22, a second sshd on port 2222 offering keyboard-interactive but not
// password, a loopback-only service and a fresh host key.
const setup = `set -e
adduser -D -s /bin/sh alice
echo "alice:$ABX_PW" | chpasswd
adduser -D -s /bin/sh bob
echo 'bob:*' | chpasswd -e
mkdir -p /home/bob/.ssh
printf '%s\n' "$ABX_PUB" > /home/bob/.ssh/authorized_keys
chown -R bob:bob /home/bob/.ssh
chmod 700 /home/bob/.ssh
chmod 600 /home/bob/.ssh/authorized_keys
rm -f /etc/ssh/ssh_host_*
ssh-keygen -q -t ed25519 -N '' -f /etc/ssh/ssh_host_ed25519_key
cat > /etc/ssh/sshd_config <<'EOF'
Port 22
HostKey /etc/ssh/ssh_host_ed25519_key
UsePAM yes
PasswordAuthentication yes
KbdInteractiveAuthentication yes
PubkeyAuthentication yes
AllowTcpForwarding yes
AllowStreamLocalForwarding yes
MaxAuthTries 10
LogLevel VERBOSE
Subsystem sftp /usr/lib/ssh/sftp-server
EOF
sed -e 's/^Port 22$/Port 2222/' -e 's/^PasswordAuthentication yes$/PasswordAuthentication no/' \
  /etc/ssh/sshd_config > /etc/ssh/sshd_kbd_config
socat TCP-LISTEN:` + "7777" + `,bind=127.0.0.1,fork,reuseaddr SYSTEM:'echo ` + LoopbackGreeting + `' &
/usr/sbin/sshd.pam -D -e -f /etc/ssh/sshd_kbd_config &
exec /usr/sbin/sshd.pam -D -e
`

// Server is a running test sshd.
type Server struct {
	t testing.TB
	// Base is the private temporary directory (short, under /tmp).
	Base string
	// Container is the container name.
	Container string
	// Port offers password, keyboard-interactive and publickey; KbdPort
	// keyboard-interactive and publickey only. Both on 127.0.0.1.
	Port, KbdPort string
	// Password is alice's password.
	Password string
	// Key is bob's private key (no passphrase).
	Key string
	// ConfigFile is the ssh_config every ssh must use with -F. It also
	// defines Host abx-alias (bob on Port).
	ConfigFile string
}

// Start builds the image if needed, starts the container and isolates
// the test's environment. It skips the test unless ABX_SSH_TEST=1.
func Start(t testing.TB) *Server {
	if os.Getenv("ABX_SSH_TEST") != "1" {
		t.Skip("set ABX_SSH_TEST=1 to run against a temporary sshd container")
	}
	for _, bin := range []string{"docker", "ssh", "ssh-keygen"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Fatalf("%s not found", bin)
		}
	}
	kh := userKnownHostsFile()
	before := statString(kh)
	t.Cleanup(func() {
		if after := statString(kh); after != before {
			t.Errorf("~/.ssh/known_hosts changed: %s -> %s", before, after)
		}
	})

	// A short base keeps control sockets in the primary layout.
	base, err := os.MkdirTemp("/tmp", "abx-it")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{t: t, Base: base, Password: "pw-" + RandHex(8)}
	t.Cleanup(func() { os.RemoveAll(base) }) // includes the private key
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "st"))
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("DISPLAY", "")

	s.Key = filepath.Join(base, "id_bob")
	Run(t, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "abx-test", "-f", s.Key)
	pub, err := os.ReadFile(s.Key + ".pub")
	if err != nil {
		t.Fatal(err)
	}

	build := exec.Command("docker", "build", "-q", "--label", label, "-t", image, "-")
	build.Stdin = strings.NewReader(dockerfile)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("docker build: %v\n%s", err, out)
	}
	s.Container = "abx-test-sshd-" + RandHex(4)
	Run(t, "docker", "run", "-d", "--name", s.Container, "--label", label,
		"-p", "127.0.0.1::22", "-p", "127.0.0.1::2222",
		"-e", "ABX_PW="+s.Password, "-e", "ABX_PUB="+strings.TrimSpace(string(pub)),
		image, "sh", "-c", setup)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", s.Container).Run() })
	s.Port = s.hostPort("22/tcp")
	s.KbdPort = s.hostPort("2222/tcp")
	for _, p := range []string{s.Port, s.KbdPort} {
		if err := waitBanner("127.0.0.1:" + p); err != nil {
			t.Fatalf("sshd not ready: %v\n%s", err, s.Logs())
		}
	}

	s.ConfigFile = filepath.Join(base, "ssh_config")
	conf := fmt.Sprintf(`Host abx-alias
  HostName 127.0.0.1
  Port %s
  User bob
Host *
  GlobalKnownHostsFile /dev/null
  UserKnownHostsFile %s
  ControlMaster no
  ControlPath none
  IdentityAgent none
  CheckHostIP no
  UpdateHostKeys no
`, s.Port, filepath.Join(base, "known_hosts.default"))
	if err := os.WriteFile(s.ConfigFile, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *Server) hostPort(p string) string {
	hp := Run(s.t, "docker", "port", s.Container, p)
	_, port, _ := strings.Cut(strings.Split(hp, "\n")[0], "127.0.0.1:")
	if port == "" {
		s.t.Fatalf("docker port %s: %q", p, hp)
	}
	return port
}

// Logs returns the output of both sshd processes.
func (s *Server) Logs() string {
	out, _ := exec.Command("docker", "logs", s.Container).CombinedOutput()
	return string(out)
}

// Count counts matches of re in Logs.
func (s *Server) Count(re string) int {
	return len(regexp.MustCompile(re).FindAllString(s.Logs(), -1))
}

// Run runs a command and fails the test on error; it returns the trimmed
// combined output.
func Run(t testing.TB, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// RandHex returns 2n random hex digits.
func RandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// userKnownHostsFile is ~/.ssh/known_hosts of the real user, which tests
// must never touch. It is resolved before HOME is replaced.
func userKnownHostsFile() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(h, ".ssh", "known_hosts")
}

func statString(p string) string {
	if p == "" {
		return ""
	}
	st, err := os.Stat(p)
	if err != nil {
		return err.Error()
	}
	return fmt.Sprint(st.ModTime().UnixNano(), st.Size())
}

func waitBanner(addr string) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			line, rerr := bufio.NewReader(c).ReadString('\n')
			c.Close()
			if rerr == nil && strings.HasPrefix(line, "SSH-2.0") {
				return nil
			}
			err = rerr
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}
