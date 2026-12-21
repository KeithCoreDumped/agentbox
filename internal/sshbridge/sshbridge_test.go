package sshbridge

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestProxyCommand(t *testing.T) {
	cases := []struct{ ab, target, user, want string }{
		{"/opt/bin/agentbox", "a1b2c3", "", `'/opt/bin/agentbox' 'ssh-proxy' '--target' 'a1b2c3'`},
		{"~/.local/bin/agentbox", "/home/a/src/p", "", `"$HOME"/'.local/bin/agentbox' 'ssh-proxy' '--target' '/home/a/src/p'`},
		{"/x/it's", "~/w", "pg:pg", `'/x/it'\''s' 'ssh-proxy' '--target' '~/w' '--user' 'pg:pg'`},
	}
	for _, c := range cases {
		if got := ProxyCommand(c.ab, c.target, c.user); got != c.want {
			t.Errorf("ProxyCommand(%q, %q, %q) = %s, want %s", c.ab, c.target, c.user, got, c.want)
		}
	}
}

// The quoted command, run by a real sh, yields exactly the intended argv.
func TestProxyCommandShellRoundTrip(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	home := t.TempDir()
	script := `printf '%s\n' "$0" "$@"`
	ab := filepath.Join(home, "bin", "agentbox")
	if err := os.MkdirAll(filepath.Dir(ab), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ab, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{ab, "~/bin/agentbox"} {
		cmd := exec.Command(sh, "-c", ProxyCommand(path, "/w/a b'$(id)", "u"))
		cmd.Env = append(os.Environ(), "HOME="+home)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		want := ab + "\nssh-proxy\n--target\n/w/a b'$(id)\n--user\nu\n"
		if string(out) != want {
			t.Errorf("%s: got %q, want %q", path, out, want)
		}
	}
}

func TestOuterArgvVia(t *testing.T) {
	argv := OuterArgvVia(Dest{User: "u", Host: "gpu-host", Port: "2222"}, "/s/cm", "cmd")
	if argv[0] != "ssh" || argv[len(argv)-3] != "--" || argv[len(argv)-2] != "gpu-host" || argv[len(argv)-1] != "cmd" {
		t.Fatalf("argv = %q", argv)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{"-S /s/cm", "ControlMaster=no", "ProxyCommand=/usr/bin/false", "BatchMode=yes", "ClearAllForwardings=yes", "ForwardAgent=no", "ForwardX11=no", " -T ", "-l u", "-p 2222"} {
		if !strings.Contains(joined, want) {
			t.Errorf("argv lacks %q: %s", want, joined)
		}
	}
	for _, a := range argv[:len(argv)-3] {
		if a == "-A" || a == "-X" || a == "-Y" {
			t.Errorf("argv forwards: %s", joined)
		}
	}
}

func TestHandshakeRoundTrip(t *testing.T) {
	for _, h := range []Handshake{
		OK("0123456789abcdef"),
		Fail(CodeNoWorkspace, "no managed workspace a1b2c3"),
		Fail(CodeUpgrade, "unfinished upgrade\noperation; run `agentbox upgrade`\x1b[31m"),
		Fail(CodeInternal, ""),
	} {
		var buf bytes.Buffer
		if err := WriteHandshake(&buf, h); err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(buf.String(), "\n"); n != 1 || !strings.HasSuffix(buf.String(), "\n") {
			t.Fatalf("line %q", buf.String())
		}
		buf.WriteString("RAW\x00BYTES")
		r := bufio.NewReader(&buf)
		got, err := ReadHandshake(r)
		if err != nil {
			t.Fatalf("%q: %v", buf.String(), err)
		}
		want := h
		want.Message = SanitizeLine(h.Message, 0)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %#v, want %#v", got, want)
		}
		rest, _ := io.ReadAll(r)
		if string(rest) != "RAW\x00BYTES" {
			t.Errorf("raw bytes after handshake: %q", rest)
		}
	}
	if got := "agentbox-ssh-proxy 1 ok abc\n"; mustLine(t, OK("abc")) != got {
		t.Errorf("ok line = %q", mustLine(t, OK("abc")))
	}
	if got := mustLine(t, Fail(CodeHelper, "helper 8 < 9")); got != "agentbox-ssh-proxy 1 err helper helper 8 < 9\n" {
		t.Errorf("err line = %q", got)
	}
}

func mustLine(t *testing.T, h Handshake) string {
	t.Helper()
	s, err := h.Line()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestHandshakeLineCapped(t *testing.T) {
	line := mustLine(t, Fail(CodeInternal, strings.Repeat("é", 2000)))
	if len(line) > MaxHandshakeLine {
		t.Fatalf("line %d bytes", len(line))
	}
	if _, err := ReadHandshake(bufio.NewReader(strings.NewReader(line))); err != nil {
		t.Fatal(err)
	}
	if _, err := (Handshake{OK: true, ExecID: "a b"}).Line(); err == nil {
		t.Fatal("exec ID with space accepted")
	}
}

func TestReadHandshakeRejects(t *testing.T) {
	cases := map[string]string{
		"empty":         "",
		"no newline":    "agentbox-ssh-proxy 1 ok abc",
		"rc noise":      "Welcome to gpu-host\n",
		"version 2":     "agentbox-ssh-proxy 2 ok abc\n",
		"bad version":   "agentbox-ssh-proxy x ok abc\n",
		"ok no id":      "agentbox-ssh-proxy 1 ok\n",
		"ok two tokens": "agentbox-ssh-proxy 1 ok a b\n",
		"ok bad id":     "agentbox-ssh-proxy 1 ok a$b\n",
		"err no code":   "agentbox-ssh-proxy 1 err\n",
		"bad status":    "agentbox-ssh-proxy 1 maybe x\n",
		"too long":      "agentbox-ssh-proxy 1 err internal " + strings.Repeat("x", 2*MaxHandshakeLine) + "\n",
	}
	for name, in := range cases {
		r := bufio.NewReader(strings.NewReader(in))
		_, err := ReadHandshake(r)
		var he *HandshakeError
		if err == nil || (!errors.Is(err, ErrNoHandshake) && !errors.As(err, &he)) {
			t.Errorf("%s: err = %v", name, err)
		}
		if name == "too long" {
			// Never reads past the cap.
			if consumed := len(in) - r.Buffered(); consumed > MaxHandshakeLine+4096 {
				t.Errorf("read %d bytes", consumed)
			}
		}
	}
	// An unknown code from a newer remote stays a stable internal error.
	h, err := ReadHandshake(bufio.NewReader(strings.NewReader("agentbox-ssh-proxy 1 err quota disk full\n")))
	if err != nil || h.Code != CodeInternal || h.Message != "quota: disk full" {
		t.Fatalf("unknown code: %#v %v", h, err)
	}
	// CRLF tolerated.
	h, err = ReadHandshake(bufio.NewReader(strings.NewReader("agentbox-ssh-proxy 1 ok abc\r\n")))
	if err != nil || h.ExecID != "abc" {
		t.Fatalf("crlf: %#v %v", h, err)
	}
}

func TestAgentMessages(t *testing.T) {
	cases := []struct {
		f    *Failure
		want []string
	}{
		{ExitFailure(255, "Permission denied (publickey)."), []string{
			"agentbox: ssh gpu: cannot reach host gpu-host (ssh authentication or connection failed); stop and ask the user to run: agentbox remote check gpu"}},
		{ExitFailure(127, "sh: agentbox: not found"), []string{"agentbox was not found on host gpu-host", "stop and ask the user", "agentbox remote check gpu"}},
		{ExitFailure(126, ""), []string{"agentbox was not found on host gpu-host"}},
		{ExitFailure(1, ""), []string{"did not answer the bridge handshake", "stop and ask the user"}},
		{AsFailure(&HandshakeError{Line: "x", Reason: "bad"}), []string{"did not answer the bridge handshake"}},
		{&Failure{Kind: KindUnauthorized, ExitCode: -1}, []string{"not authorized", "stop and ask the user", "agentbox grant edit"}},
		{&Failure{Kind: KindLocalHelper, ExitCode: -1}, []string{"helper is too old", "stop and ask the user", "agentbox upgrade"}},
		{RemoteFailure(Fail(CodeNoWorkspace, "no managed workspace with ID a1b2c3")), []string{"was not found (no managed workspace with ID a1b2c3)", "stop and ask the user to fix target"}},
		{RemoteFailure(Fail(CodeUnmanaged, "/srv/p is not managed")), []string{"is not managed by agentbox", "agentbox manage on gpu-host"}},
		{RemoteFailure(Fail(CodeUpgrade, "unfinished upgrade operation; run `agentbox upgrade` to resume it")), []string{"needs maintenance", "run `agentbox upgrade` to resume it", "stop and ask the user"}},
		{RemoteFailure(Fail(CodeMaintenance, "workspace maintenance is in progress")), []string{"under maintenance", "retry in a few minutes", "agentbox remote disconnect"}},
		{RemoteFailure(Fail(CodeHelper, "container helper protocol 8, the bridge needs 9")), []string{"too old for the ssh bridge", "agentbox upgrade"}},
		{RemoteFailure(Fail(CodeConfig, "grant error")), []string{"configuration on host gpu-host is invalid", "agentbox grant check"}},
		{RemoteFailure(Fail(CodeInternal, "docker: daemon down")), []string{"failed (docker: daemon down)", "agentbox remote check gpu"}},
		{RemoteFailure(Fail(CodeNotRunning, "container pg is not running")), []string{"is not running", "start it"}},
		{&Failure{Kind: KindTimeout, Detail: "no handshake within 2m0s", ExitCode: -1}, []string{"did not answer in time", "may still be starting", "wait a few minutes and retry", "agentbox remote check gpu"}},
	}
	for _, c := range cases {
		msg := c.f.AgentMessage("gpu", "gpu-host")
		if strings.ContainsAny(msg, "\n\r") || !strings.HasPrefix(msg, "agentbox: ssh gpu: ") {
			t.Errorf("not a single prefixed line: %q", msg)
		}
		for _, w := range c.want {
			if !strings.Contains(msg, w) {
				t.Errorf("%q lacks %q", msg, w)
			}
		}
		if c.f.Error() == "" {
			t.Error("empty Error()")
		}
	}
	if msg := RemoteFailure(Fail(CodeNoWorkspace, "x")).AgentMessage("db", ""); !strings.Contains(msg, "the target on this host was not found") {
		t.Errorf("local message: %s", msg)
	}
	if msg := ExitFailure(1, "").AgentMessage("db", ""); !strings.Contains(msg, "agentbox on this host failed before the bridge handshake") || strings.Contains(msg, "install") {
		t.Errorf("local incompatible message: %s", msg)
	}
	// ssh stderr goes to host logs, never to the agent.
	f := ExitFailure(255, "secret-ish host detail")
	if strings.Contains(f.AgentMessage("gpu", "h"), "secret-ish") || !strings.Contains(f.Error(), "secret-ish") {
		t.Errorf("stderr placement: agent %q host %q", f.AgentMessage("gpu", "h"), f.Error())
	}
}

func TestParseProbe(t *testing.T) {
	out := "motd line\n" + probeBegin + "\npath=/opt/bin/agentbox\nvia=login\nversion=agentbox 1.2.3\n" + probeEnd + "\npath=/evil\n"
	r, found, ok := ParseProbe([]byte(out))
	if !ok || !found || r.Path != "/opt/bin/agentbox" || r.Via != "login" || r.Version != "agentbox 1.2.3" {
		t.Fatalf("%#v %v %v", r, found, ok)
	}
	if _, found, ok := ParseProbe([]byte("noise\n" + probeBegin + "\n" + probeEnd + "\n")); !ok || found {
		t.Fatal("empty block")
	}
	if _, _, ok := ParseProbe([]byte("path=/x\n" + probeBegin + "\npath=/x\n")); ok {
		t.Fatal("unterminated block accepted")
	}
}

func useTempState(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
}

func TestDiscoverCacheAndForget(t *testing.T) {
	useTempState(t)
	calls := 0
	run := func(_ context.Context, argv []string, stdin []byte) (Result, error) {
		calls++
		if !reflect.DeepEqual(argv, []string{"probe"}) || string(stdin) != probeScript {
			t.Errorf("argv %q", argv)
		}
		return Result{Stdout: []byte("hi from bashrc\n" + probeBegin + "\npath=/home/a/.local/bin/agentbox\nvia=default\nversion=agentbox v9\n" + probeEnd + "\n")}, nil
	}
	r, err := Discover(context.Background(), "gpu-host", []string{"probe"}, run)
	if err != nil || r.Path != "/home/a/.local/bin/agentbox" || r.Host != "gpu-host" {
		t.Fatalf("%#v %v", r, err)
	}
	if c, ok := Cached("gpu-host"); !ok || c.Path != r.Path || c.Version != "agentbox v9" {
		t.Fatalf("cached %#v %v", c, ok)
	}
	if fi, err := os.Stat(CacheFile()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("cache file: %v %v", fi, err)
	}
	if p, err := ResolvePath(context.Background(), "gpu-host", "", []string{"probe"}, run); err != nil || p != r.Path || calls != 1 {
		t.Fatalf("resolve from cache: %q %v calls=%d", p, err, calls)
	}
	if p, _ := ResolvePath(context.Background(), "gpu-host", "/explicit", []string{"probe"}, run); p != "/explicit" {
		t.Fatal("explicit ignored")
	}
	if err := Forget("gpu-host"); err != nil {
		t.Fatal(err)
	}
	if _, ok := Cached("gpu-host"); ok {
		t.Fatal("forget kept entry")
	}
	if err := Forget("never"); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolvePath(context.Background(), "gpu-host", "", []string{"probe"}, run); err != nil || calls != 2 {
		t.Fatalf("rediscover: %v calls=%d", err, calls)
	}
}

func TestDiscoverFailures(t *testing.T) {
	useTempState(t)
	ret := func(res Result) Runner {
		return func(context.Context, []string, []byte) (Result, error) { return res, nil }
	}
	cases := []struct {
		res  Result
		kind Kind
	}{
		{Result{ExitCode: 255, Stderr: []byte("Permission denied")}, KindConnect},
		{Result{Stdout: []byte(probeBegin + "\n" + probeEnd + "\n")}, KindNotFound},
		{Result{Stdout: []byte(probeBegin + "\npath=/a b/agentbox\n" + probeEnd + "\n")}, KindNotFound},
		{Result{ExitCode: 1, Stdout: []byte("fish: unknown command sh\n")}, KindIncompatible},
	}
	for i, c := range cases {
		_, err := Discover(context.Background(), "h", []string{"probe"}, ret(c.res))
		var f *Failure
		if !errors.As(err, &f) || f.Kind != c.kind {
			t.Errorf("case %d: %v", i, err)
		}
	}
	if _, ok := Cached("h"); ok {
		t.Fatal("failure cached")
	}
}

// The probe script itself, run by a local sh: an rc-noisy login shell
// and ~/.local/bin both work, and the sentinel block survives the noise.
func TestProbeScriptRuns(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	ab := filepath.Join(bin, "agentbox")
	if err := os.WriteFile(ab, []byte("#!/bin/sh\necho 'agentbox 9.9.9'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A fake login shell that prints noise and finds agentbox elsewhere.
	other := filepath.Join(home, "opt")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	ab2 := filepath.Join(other, "agentbox")
	if err := os.WriteFile(ab2, []byte("#!/bin/sh\necho 'agentbox 1.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeShell := filepath.Join(home, "fakesh")
	if err := os.WriteFile(fakeShell, []byte("#!/bin/sh\necho 'welcome!'\necho "+ab2+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(env ...string) Remote {
		cmd := exec.Command(sh, "-s")
		cmd.Stdin = strings.NewReader(probeScript)
		cmd.Env = append([]string{"PATH=/usr/bin:/bin"}, env...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("probe: %v", err)
		}
		r, found, ok := ParseProbe(out)
		if !ok || !found {
			t.Fatalf("probe output %q", out)
		}
		return r
	}
	if r := run("HOME="+home, "SHELL="+fakeShell); r.Path != ab || r.Via != "default" || r.Version != "agentbox 9.9.9" {
		t.Fatalf("default: %#v", r)
	}
	if err := os.Remove(ab); err != nil {
		t.Fatal(err)
	}
	if r := run("HOME="+home, "SHELL="+fakeShell); r.Path != ab2 || r.Via != "login" || r.Version != "agentbox 1.0" {
		t.Fatalf("login: %#v", r)
	}
}

func TestRemoteArgsCommand(t *testing.T) {
	if got := RemoteArgsCommand("~/bin/agentbox", "ssh", "disconnect", "--id", "ab12"); got != `"$HOME"/'bin/agentbox' 'ssh' 'disconnect' '--id' 'ab12'` {
		t.Fatalf("got %s", got)
	}
	if got := RemoteArgsCommand("/opt/a b", "x'y"); got != `'/opt/a b' 'x'\''y'` {
		t.Fatalf("got %s", got)
	}
}

func TestRemoteInboundRegistry(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	remove, err := RegisterRemoteInbound(RemoteInbound{ID: "abc123", PID: 42, Kind: "container", Target: "pg", Started: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	list, err := RemoteInboundSessions()
	if err != nil || len(list) != 1 || list[0].PID != 42 || list[0].Target != "pg" {
		t.Fatalf("%+v %v", list, err)
	}
	if _, err := RegisterRemoteInbound(RemoteInbound{ID: "../x"}); err == nil {
		t.Fatal("bad id accepted")
	}
	// A record nobody holds is stale and dropped.
	stale := filepath.Join(RemoteInboundDir(), "dead.json")
	if err := os.WriteFile(stale, []byte(`{"id":"dead","pid":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if list, _ := RemoteInboundSessions(); len(list) != 1 {
		t.Fatalf("stale record listed: %+v", list)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale record kept")
	}
	remove()
	if list, _ := RemoteInboundSessions(); len(list) != 0 {
		t.Fatalf("after remove: %+v", list)
	}
}
