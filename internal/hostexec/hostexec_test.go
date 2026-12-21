package hostexec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
	"github.com/KeithCoreDumped/agentbox/internal/sshd"
)

var muxOpts = []string{"-o", "ControlMaster=no", "-o", "ProxyCommand=/usr/bin/false", "-o", "BatchMode=yes", "-o", "LogLevel=ERROR"}

func want(extra []string, tail ...string) []string {
	w := append([]string{"ssh", "-F", "/cfg", "-S", "/s/k"}, muxOpts...)
	w = append(w, "-l", "alice", "-p", "2222")
	w = append(w, extra...)
	w = append(w, "--", "::1")
	return append(w, tail...)
}

func TestArgv(t *testing.T) {
	t.Cleanup(sshbridge.SetSSHConfigForTest("/cfg"))
	d, err := sshbridge.ParseDest("alice@[::1]:2222")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		req  sshd.Request
		want []string
	}{
		{sshd.Request{Command: "echo 'a b'; exit 3"}, want([]string{"-T"}, "echo 'a b'; exit 3")},
		{sshd.Request{}, want([]string{"-T"})},
		{sshd.Request{PTY: &sshd.PTY{Term: "xterm"}}, want([]string{"-tt"})},
		{sshd.Request{Command: "top", PTY: &sshd.PTY{}}, want([]string{"-tt"}, "top")},
		{sshd.Request{Subsystem: "sftp"}, want([]string{"-T", "-s"}, "sftp")},
	} {
		if got := sessionArgv(d, "/s/k", tc.req); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("sessionArgv(%+v) =\n%q\nwant\n%q", tc.req, got, tc.want)
		}
	}
	if got, w := dialArgv(d, "/s/k", "fe80::1", 5432), want([]string{"-v", "-W", "[fe80::1]:5432"}); !reflect.DeepEqual(got, w) {
		t.Errorf("dialArgv =\n%q\nwant\n%q", got, w)
	}
	if got := forwardSpec("127.0.0.1", 0, "/tmp/abx-hx-1/r1.sock"); got != "127.0.0.1:0:/tmp/abx-hx-1/r1.sock" {
		t.Errorf("forwardSpec = %q", got)
	}
	if got := forwardSpec("::1", 8080, "/t/r.sock"); got != "[::1]:8080:/t/r.sock" {
		t.Errorf("forwardSpec v6 = %q", got)
	}
	for _, h := range []string{"", "-oProxyCommand=x", "a b", "a\nb", "[::1]", "a/b"} {
		if checkHost(h) == nil {
			t.Errorf("checkHost(%q) accepted", h)
		}
	}
	for _, h := range []string{"127.0.0.1", "::1", "db.internal", "localhost"} {
		if err := checkHost(h); err != nil {
			t.Errorf("checkHost(%q): %v", h, err)
		}
	}
}

func TestMuxFailureFilter(t *testing.T) {
	refused := "Control socket connect(/s/k): Connection refused\n"
	for _, tc := range []struct {
		out           string
		maybe, failed bool
	}{
		{"", true, false},
		{"Contr", true, false},
		{"Control socket connect(/s/k): Conn", true, false},
		{refused, true, true},
		{strings.ReplaceAll(refused, "\n", "\r\n"), true, true},
		{"mux_client_hello_exchange: read packet failed\n", true, true},
		{refused + "bash: x", false, false},
		{"Last login: Mon", false, false},
		{"mux_client_request_session: read from master failed: Broken pipe\n", false, false},
		{"C\n", false, false},
	} {
		if got := mayBeMuxFailure([]byte(tc.out)); got != tc.maybe {
			t.Errorf("mayBeMuxFailure(%q) = %v", tc.out, got)
		}
		if got := muxConnectFailed([]byte(tc.out)); got != tc.failed {
			t.Errorf("muxConnectFailed(%q) = %v", tc.out, got)
		}
	}

	var f muxFilter
	if out := f.feed([]byte("Control socket ")); len(out) != 0 {
		t.Fatalf("held prefix emitted: %q", out)
	}
	if out := f.feed([]byte("connect(/s/k): Connection refused\n")); len(out) != 0 {
		t.Fatalf("held message emitted: %q", out)
	}
	if string(f.flush()) != refused {
		t.Fatal("flush lost the held message")
	}
	f = muxFilter{}
	f.feed([]byte("Cont"))
	if out := f.feed([]byte("ent\n")); string(out) != "Content\n" {
		t.Fatalf("diverging output: %q", out)
	}
	if out := f.feed([]byte("Control socket connect(")); string(out) != "Control socket connect(" {
		t.Fatalf("filter held after passing: %q", out)
	}
}

func TestExitCodeAndEnv(t *testing.T) {
	run := func(script string) error { return exec.Command("sh", "-c", script).Run() }
	for script, want := range map[string]int{"exit 0": 0, "exit 3": 3, "exit 255": 255, "kill -9 $$": 137} {
		if got := exitCode(run(script)); got != want {
			t.Errorf("exitCode(%s) = %d, want %d", script, got, want)
		}
	}
	if got := exitCode(errors.New("x")); got != 255 {
		t.Errorf("exitCode(other) = %d", got)
	}
	if got := envNames([][2]string{{"LC_ALL", "C"}, {"LANG", "x"}, {"LC_ALL", "y"}}); got != "LANG LC_ALL" {
		t.Errorf("envNames = %q", got)
	}
	t.Setenv("TERM", "dumb")
	env := ptyEnv("xterm-256color")
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, "TERM=") {
			n++
		}
	}
	if n != 1 || env[len(env)-1] != "TERM=xterm-256color" {
		t.Errorf("ptyEnv TERM entries: %d, last %q", n, env[len(env)-1])
	}
	for _, kv := range ptyEnv("") {
		if strings.HasPrefix(kv, "TERM=") {
			t.Errorf("ptyEnv(\"\") kept %q", kv)
		}
	}
}

// stubSSH is a fake ssh on PATH. A master (-N) creates its ControlPath
// file and the "alive" marker; -O check succeeds only while that marker
// exists, and every other use without it fails the way ssh does with a
// stale control socket. Sessions run their command locally with sh.
const stubSSH = `#!/bin/sh
dir=@DIR@
printf '%s\n' "$*" >> "$dir/argv.log"
op= master= w= spec= cmd= dd= host= prev= cp=
for a in "$@"; do
  if [ -n "$dd" ]; then
    if [ -z "$host" ]; then host=$a; else cmd=$a; fi
    continue
  fi
  case $prev in -O) op=$a;; -W) w=$a;; -R) spec=$a;; esac
  case $a in --) dd=1;; -N) master=1;; ControlPath=*) cp=${a#ControlPath=};; esac
  prev=$a
done
refuse() { echo "Control socket connect($dir/sock): Connection refused" >&2; exit 255; }
alive() { [ -e "$dir/alive" ]; }
if [ -n "$master" ]; then : > "$cp"; : > "$dir/alive"; echo m >> "$dir/masters"; exit 0; fi
case $op in
check) alive && exit 0; refuse;;
exit) rm -f "$dir/alive"; exit 0;;
forward) alive || refuse; case $spec in *:0:*) echo 34017;; esac; exit 0;;
cancel) alive || refuse; [ -e "$dir/cancel_fail" ] && echo "mux_client_forward: forwarding request failed: port not forwarded" >&2; exit 0;;
esac
alive || refuse
if [ -n "$w" ]; then
  if [ -e "$dir/w_refuse" ]; then echo "Stdio forwarding request failed: Session open refused by peer" >&2; exit 255; fi
  echo "debug1: mux_client_request_stdio_fwd: master session id: 2" >&2
  exec cat
fi
exec sh -c "$cmd"
`

type stub struct {
	dir string
	e   *Exec
	log bytes.Buffer
	mu  sync.Mutex
}

func (s *stub) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.log.Write(b)
}

func (s *stub) logged() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.log.String()
}

func (s *stub) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(s.dir, name))
	return string(b)
}

func (s *stub) touch(name string) {
	if err := os.WriteFile(filepath.Join(s.dir, name), nil, 0o600); err != nil {
		panic(err)
	}
}

func newStub(t *testing.T) *stub {
	dir, err := os.MkdirTemp("/tmp", "abx-hxu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(strings.ReplaceAll(stubSSH, "@DIR@", dir)), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "st"))
	t.Cleanup(sshbridge.SetSSHConfigForTest(filepath.Join(dir, "ssh_config")))
	s := &stub{dir: dir}
	e, err := New(context.Background(), sshbridge.Dest{Host: "stubhost"}, sshbridge.Auth{}, s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	s.e = e
	return s
}

type result struct {
	stdout, stderr string
	code           int
}

func runSession(t *testing.T, x sshd.Executor, req sshd.Request, stdin string) result {
	t.Helper()
	p, err := x.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("Start(%+v): %v", req, err)
	}
	go func() {
		_, _ = io.WriteString(p.Stdin(), stdin)
		_ = p.Stdin().Close()
	}()
	var out, errb bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _, _ = io.Copy(&out, p.Stdout()) }()
	if p.Stderr() != nil {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = io.Copy(&errb, p.Stderr()) }()
	}
	wg.Wait()
	return result{out.String(), errb.String(), p.Wait().Code}
}

func TestSessionsWithStub(t *testing.T) {
	s := newStub(t)
	x := s.e.Executor()

	if r := runSession(t, x, sshd.Request{Command: "cat; echo err >&2; exit 3"}, "in\n"); r != (result{"in\n", "err\n", 3}) {
		t.Fatalf("exec: %+v", r)
	}
	if r := runSession(t, x, sshd.Request{Command: "echo $TERM; stty size", PTY: &sshd.PTY{Term: "xterm-abx", Cols: 100, Rows: 30}}, ""); !strings.Contains(r.stdout, "xterm-abx") || !strings.Contains(r.stdout, "30 100") || r.code != 0 {
		t.Fatalf("pty: %+v", r)
	}
	if r := runSession(t, x, sshd.Request{Command: "echo ${ABX_X-unset}", Env: [][2]string{{"ABX_X", "secret-value"}}}, ""); r.stdout != "unset\n" {
		t.Fatalf("env passed: %+v", r)
	}
	if l := s.logged(); !strings.Contains(l, "ABX_X") || strings.Contains(l, "secret-value") {
		t.Fatalf("env log: %q", l)
	}
	if _, err := x.Start(context.Background(), sshd.Request{Subsystem: "x11"}); err == nil {
		t.Fatal("unknown subsystem accepted")
	}

	// A remote 255 with the master alive is passed through, nothing renewed.
	if r := runSession(t, x, sshd.Request{Command: "echo 'Control socket connect(x): y' >&2; exit 255"}, ""); r.code != 255 || r.stderr != "Control socket connect(x): y\n" {
		t.Fatalf("remote 255: %+v", r)
	}
	if n := strings.Count(s.read("masters"), "m"); n != 1 {
		t.Fatalf("masters started: %d, want 1", n)
	}

	// Master killed, stale socket left: the channel fails to connect,
	// -O check fails, the master is renewed once and the channel opened
	// again; the client never sees ssh's complaint.
	os.Remove(filepath.Join(s.dir, "alive"))
	if r := runSession(t, x, sshd.Request{Command: "echo again"}, ""); r != (result{"again\n", "", 0}) {
		t.Fatalf("after master loss: %+v", r)
	}
	if n := strings.Count(s.read("masters"), "m"); n != 2 {
		t.Fatalf("masters started: %d, want 2", n)
	}

	// Socket gone too: renewed before the channel opens.
	os.Remove(filepath.Join(s.dir, "alive"))
	os.Remove(s.e.sock)
	if r := runSession(t, x, sshd.Request{Command: "echo third", PTY: &sshd.PTY{Cols: 80, Rows: 24}}, ""); !strings.Contains(r.stdout, "third") || r.code != 0 {
		t.Fatalf("after socket loss: %+v", r)
	}
	if n := strings.Count(s.read("masters"), "m"); n != 3 {
		t.Fatalf("masters started: %d, want 3", n)
	}

	// Renewal fails (the stub master cannot be started): one attempt, a
	// clear error, 255.
	os.Remove(filepath.Join(s.dir, "alive"))
	if err := os.Chmod(filepath.Dir(s.e.sock), 0o500); err != nil {
		t.Fatal(err)
	}
	r := runSession(t, x, sshd.Request{Command: "echo never"}, "")
	_ = os.Chmod(filepath.Dir(s.e.sock), 0o700)
	if r.code != 255 || r.stdout != "" || !strings.Contains(r.stderr, "cannot reach host stubhost") {
		t.Fatalf("failed renewal: %+v", r)
	}

	if strings.Contains(s.read("argv.log"), "-O exit") {
		t.Fatal("hostexec sent -O exit")
	}
}

func TestHangupAndDisconnect(t *testing.T) {
	s := newStub(t)
	x := s.e.Executor()
	start := func(req sshd.Request) sshd.Process {
		p, err := x.Start(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = io.Copy(io.Discard, p.Stdout()) }()
		if p.Stderr() != nil {
			go func() { _, _ = io.Copy(io.Discard, p.Stderr()) }()
		}
		return p
	}
	p1 := start(sshd.Request{Command: "sleep 31"})
	p2 := start(sshd.Request{Command: "sleep 32", PTY: &sshd.PTY{Cols: 80, Rows: 24}})
	if err := p2.Resize(120, 40, 0, 0); err != nil {
		t.Fatal(err)
	}
	if p1.Resize(1, 1, 0, 0) == nil || p1.Signal("INT") == nil {
		t.Fatal("resize or signal without support succeeded")
	}
	t0 := time.Now()
	p1.Hangup()
	p1.Wait()
	x.Disconnect([]sshd.Process{p2})
	p2.Wait()
	if d := time.Since(t0); d > 2*clientExitWait {
		t.Fatalf("hangup took %v", d)
	}
	out, _ := exec.Command("ps", "-axo", "command").Output()
	if strings.Contains(string(out), "sleep 31") || strings.Contains(string(out), "sleep 32") {
		t.Fatalf("session processes left:\n%s", out)
	}
	if len(s.e.procs) != 0 {
		t.Fatalf("procs still tracked: %d", len(s.e.procs))
	}
}

func TestForwardingWithStub(t *testing.T) {
	s := newStub(t)
	f := s.e.Forwarder()
	ctx := context.Background()

	c, err := f.Dial(ctx, "127.0.0.1", 7777)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(c, "ping"); err != nil {
		t.Fatal(err)
	}
	_ = c.(interface{ CloseWrite() error }).CloseWrite()
	if b, _ := io.ReadAll(c); string(b) != "ping" {
		t.Fatalf("-W echo: %q", b)
	}
	_ = c.Close()

	s.touch("w_refuse")
	_, err = f.Dial(ctx, "127.0.0.1", 7778)
	if err == nil || !strings.Contains(err.Error(), "Session open refused by peer") || !strings.Contains(err.Error(), "127.0.0.1:7778") {
		t.Fatalf("refused -W: %v", err)
	}
	os.Remove(filepath.Join(s.dir, "w_refuse"))

	// Master lost: the dial is retried once on a renewed master.
	os.Remove(filepath.Join(s.dir, "alive"))
	c, err = f.Dial(ctx, "127.0.0.1", 7777)
	if err != nil {
		t.Fatalf("dial after master loss: %v", err)
	}
	_ = c.Close()

	l, err := f.Listen(ctx, "127.0.0.1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if a, ok := l.Addr().(*net.TCPAddr); !ok || a.Port != 34017 || a.IP.String() != "127.0.0.1" {
		t.Fatalf("Addr = %v", l.Addr())
	}
	ul := l.(*listener)
	path := strings.TrimPrefix(ul.spec, "127.0.0.1:0:")
	if st, err := os.Stat(filepath.Dir(path)); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("socket dir: %v %v", st, err)
	}
	go func() {
		c, err := net.Dial("unix", path)
		if err == nil {
			io.WriteString(c, "from-remote")
			c.Close()
		}
	}()
	ac, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if ra, ok := ac.RemoteAddr().(*net.TCPAddr); !ok || ra.Port != 34017 {
		t.Fatalf("accepted RemoteAddr = %v", ac.RemoteAddr())
	}
	if _, ok := ac.(interface{ CloseWrite() error }); !ok {
		t.Fatal("accepted connection lost CloseWrite")
	}
	if b, _ := io.ReadAll(ac); string(b) != "from-remote" {
		t.Fatalf("accepted: %q", b)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("socket left: %v", err)
	}
	argv := s.read("argv.log")
	if !strings.Contains(argv, "-O forward -R 127.0.0.1:0:"+path+" -- stubhost") || !strings.Contains(argv, "-O cancel -R 127.0.0.1:0:"+path+" -- stubhost") {
		t.Fatalf("forward/cancel argv:\n%s", argv)
	}

	l2, err := f.Listen(ctx, "127.0.0.1", 8080)
	if err != nil {
		t.Fatal(err)
	}
	if l2.Addr().String() != "127.0.0.1:8080" {
		t.Fatalf("fixed port Addr = %v", l2.Addr())
	}
	s.touch("cancel_fail")
	if err := l2.Close(); err == nil || !strings.Contains(err.Error(), "port not forwarded") {
		t.Fatalf("failed cancel: %v", err)
	}

	l3, err := f.Listen(ctx, "127.0.0.1", 0)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(l3.(*listener).spec[len("127.0.0.1:0:"):])
	if err := s.e.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("socket dir left after Close: %v", err)
	}
	if len(s.e.lns) != 0 || len(s.e.conns) != 0 {
		t.Fatal("listeners or conns still tracked after Close")
	}
	if strings.Contains(s.read("argv.log"), "-O exit") {
		t.Fatal("Close sent -O exit")
	}
}
