package sshbridge

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestControlPathLimits(t *testing.T) {
	key := "0123456789abcdef"
	base := shortTempDir(t)

	// The default layout fits: ~/.local/state/agentbox/cm/<16hex>.
	home := "/Users/someone"
	if p := filepath.Join(home, ".local/state/agentbox/cm", key); len(p) > 86 {
		t.Fatalf("default control path %s (%d bytes) exceeds the macOS limit", p, len(p))
	}

	for _, max := range []int{86, 90} {
		// A primary path of exactly max bytes is used.
		pad := max - len(base) - len("/cm/") - len(key) - 1
		primary := filepath.Join(base, strings.Repeat("p", pad), "cm")
		if err := os.MkdirAll(filepath.Dir(primary), 0o700); err != nil {
			t.Fatal(err)
		}
		got, err := controlPath(primary, base, key, max)
		if err != nil {
			t.Fatal(err)
		}
		if got != filepath.Join(primary, key) || len(got) != max {
			t.Fatalf("max %d: got %s (%d bytes), want the primary path of %d bytes", max, got, len(got), max)
		}
		if st, err := os.Stat(primary); err != nil || st.Mode().Perm() != 0o700 {
			t.Fatalf("primary dir mode: %v %v", st, err)
		}

		// One byte longer falls back to <base>/abx-<uid>.
		primary = filepath.Join(base, strings.Repeat("q", pad+1), "cm")
		got, err = controlPath(primary, base, key, max)
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(base, "abx-"+strconv.Itoa(os.Getuid()), key)
		if got != want {
			t.Fatalf("max %d: got %s, want fallback %s", max, got, want)
		}
		if _, err := os.Stat(primary); !os.IsNotExist(err) {
			t.Fatalf("primary dir created although unused: %v", err)
		}
	}

	// The fallback directory is tightened to 0700.
	fb := filepath.Join(base, "abx-"+strconv.Itoa(os.Getuid()))
	if err := os.Chmod(fb, 0o755); err != nil {
		t.Fatal(err)
	}
	long := filepath.Join(base, strings.Repeat("x", 100))
	if _, err := controlPath(long, base, key, 86); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(fb); st.Mode().Perm() != 0o700 {
		t.Fatalf("fallback dir mode %v, want 0700", st.Mode().Perm())
	}

	// A symlink in place of the fallback directory is refused.
	base2 := shortTempDir(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(base2, "abx-"+strconv.Itoa(os.Getuid()))); err != nil {
		t.Fatal(err)
	}
	if _, err := controlPath(long, base2, key, 86); err == nil {
		t.Fatal("fallback through a symlink accepted")
	}

	// A fallback that is itself too long is an error.
	if _, err := controlPath(long, filepath.Join(base, strings.Repeat("y", 80)), key, 86); err == nil {
		t.Fatal("too long fallback accepted")
	}
}

func TestControlPathMax(t *testing.T) {
	want := 86
	if runtime.GOOS == "linux" {
		want = 90
	}
	if got := ControlPathMax(); got != want {
		t.Fatalf("ControlPathMax() = %d, want %d", got, want)
	}
}

func TestAuthValidateAndKey(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := (Auth{Password: "p", Identity: "~/.ssh/id"}).Validate(); err == nil {
		t.Fatal("password with identity accepted")
	}
	if err := (Auth{Password: "a\nb"}).Validate(); err == nil {
		t.Fatal("password with newline accepted")
	}
	if err := (Auth{Identity: "id_rsa"}).Validate(); err == nil {
		t.Fatal("relative identity accepted")
	}
	for _, a := range []Auth{{}, {Password: "x"}, {Identity: "~/.ssh/id"}, {Identity: "/k"}} {
		if err := a.Validate(); err != nil {
			t.Fatalf("%+v: %v", a.Method(), err)
		}
	}

	d, _ := ParseDest("alice@DB.example:22")
	dl, _ := ParseDest("alice@db.example:22")
	pw := Auth{Password: "hunter2"}
	k := pw.Key(d)
	if len(k) != 16 || strings.Trim(k, "0123456789abcdef") != "" {
		t.Fatalf("key %q is not 16 hex digits", k)
	}
	if pw.Key(dl) != k {
		t.Fatal("host case changes the key")
	}
	other := map[string]string{
		"other password": Auth{Password: "hunter3"}.Key(d),
		"identity":       Auth{Identity: "/k"}.Key(d),
		"default":        Auth{}.Key(d),
		"other port":     pw.Key(Dest{User: "alice", Host: "db.example", Port: "23"}),
		"other user":     pw.Key(Dest{User: "bob", Host: "db.example", Port: "22"}),
	}
	for what, ok := range other {
		if ok == k {
			t.Errorf("%s gives the same key", what)
		}
	}
	if (Auth{Identity: "~/k"}).Key(d) != (Auth{Identity: ExpandHome("~/k")}).Key(d) {
		t.Fatal("~ and expanded identity differ")
	}
	st, err := os.Stat(keySecretFile())
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key secret file: %v %v", st, err)
	}
}

func TestArgv(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/st")
	old := sshConfigFile
	t.Cleanup(func() { sshConfigFile = old })
	sshConfigFile = "/cfg"
	d, _ := ParseDest("alice@[::1]:2222")
	mux := []string{"-o", "ControlMaster=no", "-o", "ProxyCommand=/usr/bin/false", "-o", "BatchMode=yes", "-o", "LogLevel=ERROR"}
	want := append([]string{"ssh", "-F", "/cfg", "-S", "/s/k"}, mux...)
	want = append(want, "-l", "alice", "-p", "2222", "-W", "127.0.0.1:80", "--", "::1")
	if got := ExecArgv(d, "/s/k", "-W", "127.0.0.1:80"); !reflect.DeepEqual(got, want) {
		t.Fatalf("ExecArgv =\n%q\nwant\n%q", got, want)
	}

	via := OuterArgvVia(Dest{Host: "cistn02"}, "/s/100%", "'/x/agentbox' ssh-proxy '/w'")
	if via[len(via)-3] != "--" || via[len(via)-2] != "cistn02" || via[len(via)-1] != "'/x/agentbox' ssh-proxy '/w'" {
		t.Fatalf("OuterArgvVia tail: %q", via)
	}
	if !contains(via, "/s/100%%") || !contains(via, "ClearAllForwardings=yes") || !contains(via, "ProxyCommand=/usr/bin/false") || !contains(via, "-T") {
		t.Fatalf("OuterArgvVia options: %q", via)
	}

	common := []string{"ControlMaster=yes", "ControlPath=/s/k", "ControlPersist=600", "ServerAliveInterval=15",
		"ServerAliveCountMax=3", "StrictHostKeyChecking=accept-new", "UserKnownHostsFile=/st/agentbox/ssh/known_hosts",
		"GlobalKnownHostsFile=/dev/null", "LogLevel=ERROR", "ClearAllForwardings=yes", "-N"}
	for _, tc := range []struct {
		a       Auth
		has     []string
		hasNot  []string
		wantEnd []string
	}{
		{Auth{}, []string{"BatchMode=yes"}, []string{"-i", "NumberOfPasswordPrompts=1"}, nil},
		{Auth{Identity: "/k/id x"}, []string{"BatchMode=yes", "-i", "/k/id x", "IdentitiesOnly=yes"}, []string{"NumberOfPasswordPrompts=1"}, nil},
		{Auth{Password: "Zq9xSecret"}, []string{"BatchMode=no", "NumberOfPasswordPrompts=1", "PreferredAuthentications=password"},
			[]string{"BatchMode=yes", "-i", "Zq9xSecret"}, nil},
	} {
		got := masterArgv(d, tc.a, "/s/k", "")
		if got[0] != "ssh" || got[1] != "-F" || got[2] != "/cfg" {
			t.Errorf("%s: no -F: %q", tc.a.Method(), got)
		}
		if tail := got[len(got)-6:]; !reflect.DeepEqual(tail, []string{"-l", "alice", "-p", "2222", "--", "::1"}) {
			t.Errorf("%s: destination %q", tc.a.Method(), tail)
		}
		for _, s := range append(common, tc.has...) {
			if !contains(got, s) {
				t.Errorf("%s: missing %q in %q", tc.a.Method(), s, got)
			}
		}
		for _, s := range tc.hasNot {
			if contains(got, s) {
				t.Errorf("%s: unexpected %q in %q", tc.a.Method(), s, got)
			}
		}
	}

	if got := masterArgv(d, Auth{Password: "x"}, "/s/k", authKbdInteractive); !contains(got, "PreferredAuthentications=keyboard-interactive") || contains(got, "PreferredAuthentications=password") {
		t.Errorf("keyboard-interactive attempt: %q", got)
	}
	if got := masterArgv(d, Auth{}, "/s/k", authKbdInteractive); contains(got, "PreferredAuthentications=keyboard-interactive") {
		t.Errorf("method applied to a non-password master: %q", got)
	}

	t.Setenv("XDG_STATE_HOME", "/st ate")
	if got := masterArgv(d, Auth{}, "/s/a b", ""); !contains(got, `ControlPath="/s/a b"`) || !contains(got, `UserKnownHostsFile="/st ate/agentbox/ssh/known_hosts"`) {
		t.Fatalf("paths with spaces not quoted: %q", got)
	}
}

func TestRetryKbdInteractive(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{SSHFailure(255, "alice@h: Permission denied (publickey,keyboard-interactive)."), true},
		{SSHFailure(255, "alice@h: Permission denied (keyboard-interactive)."), true},
		{SSHFailure(255, "alice@h: Permission denied (publickey,password,keyboard-interactive)."), false},
		{SSHFailure(255, "alice@h: Permission denied (publickey,password)."), false},
		{SSHFailure(255, "alice@h: Permission denied (publickey)."), false},
		{SSHFailure(255, "Connection refused"), false},
		{SSHFailure(1, "Permission denied (keyboard-interactive)."), false},
		{errors.New("Permission denied (keyboard-interactive)."), false},
		{nil, false},
	} {
		if got := retryKbdInteractive(tc.err); got != tc.want {
			t.Errorf("retryKbdInteractive(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func contains(argv []string, s string) bool {
	for _, a := range argv {
		if a == s {
			return true
		}
	}
	return false
}

func TestForwardHelpers(t *testing.T) {
	old := runSSH
	t.Cleanup(func() { runSSH = old })
	var last []string
	res := Result{}
	runSSH = func(_ context.Context, argv []string, _ []byte) (Result, error) {
		last = argv
		return res, nil
	}
	d := Dest{Host: "h"}
	ctx := context.Background()

	res = Result{Stdout: []byte("34017\n")}
	if p, err := Forward(ctx, d, "/s", "-R", "127.0.0.1:0:/tmp/r.sock"); err != nil || p != 34017 {
		t.Fatalf("Forward = %d, %v", p, err)
	}
	if tail := last[len(last)-6:]; !reflect.DeepEqual(tail, []string{"-O", "forward", "-R", "127.0.0.1:0:/tmp/r.sock", "--", "h"}) {
		t.Fatalf("forward argv %q", last)
	}
	res = Result{}
	if p, err := Forward(ctx, d, "/s", "-R", "127.0.0.1:17001:/tmp/r.sock"); err != nil || p != 0 {
		t.Fatalf("fixed port Forward = %d, %v", p, err)
	}
	res = Result{ExitCode: 255, Stderr: []byte("remote port forwarding failed for listen port 7777\nmaster forward request failed")}
	if _, err := Forward(ctx, d, "/s", "-R", "127.0.0.1:7777:/tmp/r.sock"); err == nil {
		t.Fatal("failed forward reported success")
	}
	if _, err := Forward(ctx, d, "/s", "-D", "1080"); err == nil {
		t.Fatal("-D accepted")
	}
	if _, err := Forward(ctx, d, "/s", "-R", "-oProxyCommand=x"); err == nil {
		t.Fatal("option-like spec accepted")
	}

	res = Result{}
	if err := CancelForward(ctx, d, "/s", "-R", "127.0.0.1:0:/tmp/r.sock"); err != nil {
		t.Fatal(err)
	}
	// ssh exits 0 when the cancel fails.
	res = Result{Stderr: []byte("port not forwarded\nmaster cancel forward request failed")}
	if err := CancelForward(ctx, d, "/s", "-R", "127.0.0.1:34017:/tmp/r.sock"); err == nil {
		t.Fatal("failed cancel (exit 0, stderr) reported success")
	}
}

func TestSSHFailureHostKey(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/st")
	stderr := `@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@
@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @
@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@
IT IS POSSIBLE THAT SOMEONE IS DOING SOMETHING NASTY!
Someone could be eavesdropping on you right now (man-in-the-middle attack)!
It is also possible that a host key has just been changed.
The fingerprint for the ED25519 key sent by the remote host is
SHA256:abc.
Please contact your system administrator.
Add correct host key in /st/agentbox/ssh/known_hosts to get rid of this message.
Offending ED25519 key in /st/agentbox/ssh/known_hosts:1
Host key for [127.0.0.1]:59734 has changed and you have requested strict checking.
Host key verification failed.`
	f := SSHFailure(255, stderr)
	if f.Kind != KindHostKey {
		t.Fatalf("kind %v", f.Kind)
	}
	want := "ssh-keygen -R '[127.0.0.1]:59734' -f /st/agentbox/ssh/known_hosts"
	if !strings.Contains(f.Detail, want) || !strings.Contains(f.Detail, "remove the old entry from /st/agentbox/ssh/known_hosts") {
		t.Fatalf("detail %q", f.Detail)
	}
	msg := f.AgentMessage("db", "cistn02")
	if strings.Contains(msg, "\n") || !strings.Contains(msg, "host key of cistn02 changed") || !strings.Contains(msg, want) {
		t.Fatalf("agent message %q", msg)
	}
	if !strings.HasPrefix(f.Error(), "ssh host key verification failed") {
		t.Fatalf("Error() %q", f.Error())
	}

	if f := SSHFailure(255, "alice@127.0.0.1: Permission denied (publickey,password,keyboard-interactive)."); f.Kind != KindConnect || f.Detail != "authentication failed" {
		t.Fatalf("permission denied: %+v", f)
	}
	if f := SSHFailure(255, "ssh: connect to host x port 22: Connection refused"); f.Kind != KindConnect || f.Detail != "" {
		t.Fatalf("connection refused: %+v", f)
	}
}

func TestCheckIdentity(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not installed")
	}
	dir := t.TempDir()
	gen := func(name, pass string) string {
		p := filepath.Join(dir, name)
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", pass, "-C", "", "-f", p).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, out)
		}
		return p
	}
	ctx := context.Background()
	plain := gen("plain", "")
	if err := CheckIdentity(ctx, plain); err != nil {
		t.Fatalf("plain key: %v", err)
	}
	pp := gen("pp", "correct horse")
	if err := CheckIdentity(ctx, pp); err == nil || !strings.Contains(err.Error(), "passphrase") {
		t.Fatalf("passphrase key: %v", err)
	}
	if err := os.Chmod(plain, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckIdentity(ctx, plain); err == nil || !strings.Contains(err.Error(), "0644") {
		t.Fatalf("0644 key: %v", err)
	}
	if err := CheckIdentity(ctx, filepath.Join(dir, "missing")); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing key: %v", err)
	}
	if err := CheckIdentity(ctx, plain+".pub"); err == nil {
		t.Fatal("public key accepted")
	} else if err := os.Chmod(plain+".pub", 0o600); err == nil {
		if err := CheckIdentity(ctx, plain+".pub"); err == nil || !strings.Contains(err.Error(), "not a usable private key") {
			t.Fatalf("public key: %v", err)
		}
	}
	if err := CheckIdentity(ctx, dir); err == nil {
		t.Fatal("directory accepted")
	}
}

func TestEnsureKnownHosts(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := EnsureKnownHosts(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(KnownHostsFile())
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("known_hosts: %v %v", st, err)
	}
	if err := os.Chmod(KnownHostsFile(), 0o400); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != 0 {
		if err := EnsureKnownHosts(); err == nil {
			t.Fatal("read-only known_hosts reported writable")
		}
	}
}
