package dockerexec

import (
	"reflect"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/sshd"
	"github.com/KeithCoreDumped/agentbox/internal/sshguest"
)

func TestParsePIDLine(t *testing.T) {
	for line, want := range map[string]int{"453\n": 453, "453\r\n": 453, "12\n": 12} {
		if got, ok := parsePIDLine(line); !ok || got != want {
			t.Fatalf("%q: %d %v", line, got, ok)
		}
	}
	for _, line := range []string{"", "453", "1\n", "x1\n", "OCI runtime exec failed: ...\n", noSFTPMarker + "\n", "99999999999\n"} {
		if _, ok := parsePIDLine(line); ok {
			t.Fatalf("%q accepted", line)
		}
	}
}

func TestStartFailure(t *testing.T) {
	cases := []struct {
		first, rest string
		code        int
		want        string
		wantCode    int
	}{
		{"", `OCI runtime exec failed: exec failed: unable to start container process: exec: "sh": executable file not found in $PATH` + "\n", 127, "has no /bin/sh", 127},
		{"OCI runtime exec failed: exec failed: unable to start container process: exec: \"sh\": executable file not found in $PATH\r\n", "", 127, "has no /bin/sh", 127},
		{noSFTPMarker + "\n", "", 127, "has no sftp-server", 127},
		{"", "Error response from daemon: container 4f2 is not running\n", 1, "is not running", 1},
		{"", "Error response from daemon: No such container: pg\n", 1, "does not exist", 1},
		{"", "weird failure\nmore\n", 126, "cannot start a session in container pg: weird failure", 126},
		{"", "", 0, "docker exec exited with 1", 1},
	}
	for _, c := range cases {
		e := startFailure("pg", c.first, c.rest, c.code)
		if !strings.Contains(e.Msg, c.want) || e.Code != c.wantCode || !strings.HasPrefix(e.Msg, "agentbox: ") {
			t.Fatalf("%q %q: %+v", c.first, c.rest, e)
		}
	}
}

func TestGenericArgs(t *testing.T) {
	g := &Generic{Container: "pg", User: "postgres"}
	got := g.args(sshd.Request{Command: "ls -l", Env: [][2]string{{"LANG", "C"}}})
	want := []string{"exec", "-i", "-u", "postgres", "-e", "LANG=C", "-e", "SSH_CLIENT=127.0.0.1 0 22", "-e", "SSH_CONNECTION=127.0.0.1 0 127.0.0.1 22", "pg", "sh", "-c", execScript, "agentbox", "ls -l"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("exec args\n got %q\nwant %q", got, want)
	}
	got = (&Generic{Container: "pg"}).args(sshd.Request{PTY: &sshd.PTY{Term: "xterm"}})
	if !reflect.DeepEqual(got[:3], []string{"exec", "-i", "-t"}) || got[len(got)-2] != shellScript || !contains(got, "TERM=xterm") {
		t.Fatalf("shell args %q", got)
	}
	got = (&Generic{Container: "pg"}).args(sshd.Request{Subsystem: "sftp", Env: [][2]string{{"A", "b"}}})
	if got[len(got)-2] != sftpScript || contains(got, "A=b") || contains(got, "-t") {
		t.Fatalf("sftp args %q", got)
	}
}

func TestWSArgs(t *testing.T) {
	w := &WS{Container: "ws1", Dir: "/w/proj", ExecID: "e1", Helper: "/usr/local/bin/agentbox-exec"}
	got := w.args(sshd.Request{Command: "make", Env: [][2]string{{"LANG", "C"}}, PTY: &sshd.PTY{Term: "xterm-256color"}}, "e1.ssh1")
	want := []string{"exec", "-i", "-t", "-w", "/w/proj", "ws1", "/usr/local/bin/agentbox-exec", sshguest.SessionFlag,
		"e1.ssh1", "--term", "xterm-256color", "--env", "LANG=C", "--env", "SSH_CLIENT=127.0.0.1 0 22", "--env", "SSH_CONNECTION=127.0.0.1 0 127.0.0.1 22", "--command", "make"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("exec args\n got %q\nwant %q", got, want)
	}
	spec, err := sshguest.ParseSessionArgs(got[8:])
	if err != nil || spec.ID != "e1.ssh1" || *spec.Command != "make" {
		t.Fatalf("round trip %+v %v", spec, err)
	}
	got = w.args(sshd.Request{}, "e1.ssh2")
	if got[len(got)-1] != "SSH_CONNECTION=127.0.0.1 0 127.0.0.1 22" || contains(got, "--command") || contains(got, "-t") {
		t.Fatalf("shell args %q", got)
	}
	got = w.args(sshd.Request{Subsystem: "sftp"}, "e1.ssh3")
	if !reflect.DeepEqual(got, []string{"exec", "-i", "-w", "/w/proj", "ws1", "/usr/local/bin/agentbox-exec", sshguest.SFTPFlag}) {
		t.Fatalf("sftp args %q", got)
	}
	if id := w.nextID(); id != "e1.ssh1" {
		t.Fatalf("first id %q", id)
	}
}

func contains(a []string, s string) bool {
	for _, x := range a {
		if x == s {
			return true
		}
	}
	return false
}
