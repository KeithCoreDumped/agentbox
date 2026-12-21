package cli

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
)

func TestParseSSHProxyContainerArgs(t *testing.T) {
	for _, c := range []struct {
		args         []string
		target, user string
		ok           bool
	}{
		{[]string{"pg-dev"}, "pg-dev", "", true},
		{[]string{"pg", "--user", "postgres"}, "pg", "postgres", true},
		{[]string{"--user", "1000:1000", "4f2a9c3b1d0e"}, "4f2a9c3b1d0e", "1000:1000", true},
		{nil, "", "", false},
		{[]string{"-x"}, "", "", false},
		{[]string{"pg", "other"}, "", "", false},
		{[]string{"pg", "--user"}, "", "", false},
		{[]string{"pg", "--user", "-u"}, "", "", false},
		{[]string{"a b"}, "", "", false},
		{[]string{"pg:1"}, "", "", false},
	} {
		target, user, ok := parseSSHProxyContainerArgs(c.args)
		if ok != c.ok || (ok && (target != c.target || user != c.user)) {
			t.Errorf("%q: %q %q %v", c.args, target, user, ok)
		}
	}
}

func TestParseSSHTargetInspect(t *testing.T) {
	got, err := parseSSHTargetInspect("abc123|/pg-dev|true\n")
	if err != nil || got != (sshTarget{ID: "abc123", Name: "pg-dev", Running: true}) {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := parseSSHTargetInspect("garbage"); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestSSHProxyContainer(t *testing.T) {
	sshProxyEnv(t)
	oInspect, oServe := sshProxyInspect, sshProxyServeContainer
	t.Cleanup(func() { sshProxyInspect, sshProxyServeContainer = oInspect, oServe })
	targets := map[string]sshTarget{
		"pg":      {ID: "cid-pg", Name: "pg", Running: true},
		"stopped": {ID: "cid-s", Name: "stopped"},
	}
	sshProxyInspect = func(name string) (sshTarget, error) {
		if tg, ok := targets[name]; ok {
			return tg, nil
		}
		return sshTarget{}, errNoSuchContainer
	}
	var served sshTarget
	var servedUser string
	sshProxyServeContainer = func(tg sshTarget, user string, _ io.Reader, stdout, _ io.Writer) (int, error) {
		served, servedUser = tg, user
		list, err := sshbridge.RemoteInboundSessions()
		if err != nil || len(list) != 1 || list[0].Target != "pg" || list[0].Kind != "container" {
			t.Errorf("inbound record: %+v %v", list, err)
		}
		io.WriteString(stdout, "SSH-2.0-raw\r\n")
		return 0, nil
	}
	code, h, rest, stderr := runProxy(t, "--container", "pg", "--user", "postgres")
	if code != 0 || !h.OK || rest != "SSH-2.0-raw\r\n" || served.ID != "cid-pg" || servedUser != "postgres" {
		t.Fatalf("exit %d handshake %#v rest %q stderr %q", code, h, rest, stderr)
	}
	if list, _ := sshbridge.RemoteInboundSessions(); len(list) != 0 {
		t.Fatalf("record left: %+v", list)
	}
	for name, want := range map[string]string{"stopped": "is not running", "nope": "no container nope"} {
		code, h, rest, _ := runProxy(t, "--container", name)
		if code != 1 || h.OK || !strings.Contains(h.Message, want) || rest != "" {
			t.Fatalf("%s: %d %#v %q", name, code, h, rest)
		}
	}
	sshProxyInspect = func(string) (sshTarget, error) { return sshTarget{}, errors.New("daemon down") }
	if code, h, _, _ := runProxy(t, "--container", "pg"); code != 1 || !strings.Contains(h.Message, "daemon down") {
		t.Fatalf("inspect error: %d %#v", code, h)
	}
	if code, h, _, _ := runProxy(t, "--container"); code != 2 || h.Code != sshbridge.CodeInternal {
		t.Fatalf("usage: %d %#v", code, h)
	}
}
