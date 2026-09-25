//go:build darwin || linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func redirectNSS(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	oldPasswd, oldGroup := passwdFile, groupFile
	passwdFile = filepath.Join(dir, "passwd")
	groupFile = filepath.Join(dir, "group")
	t.Cleanup(func() {
		passwdFile, groupFile = oldPasswd, oldGroup
	})
	return dir
}

func TestEnsureUserAddsPasswdAndGroup(t *testing.T) {
	redirectNSS(t)
	if err := os.WriteFile(passwdFile, []byte("root:x:0:0:root:/root:/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(groupFile, []byte("root:x:0:\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := ensureUser(1001, 1001); err != nil {
		t.Fatal(err)
	}
	gotPasswd := readFile(t, passwdFile)
	gotGroup := readFile(t, groupFile)
	if !strings.Contains(gotPasswd, "agent:x:1001:1001::/home/agent:/bin/sh\n") {
		t.Fatalf("passwd = %q", gotPasswd)
	}
	if !strings.Contains(gotGroup, "agent:x:1001:\n") {
		t.Fatalf("group = %q", gotGroup)
	}
}

func TestEnsureUserIdempotent(t *testing.T) {
	redirectNSS(t)
	if err := os.WriteFile(passwdFile, []byte("root:x:0:0:root:/root:/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(groupFile, []byte("root:x:0:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureUser(1001, 1001); err != nil {
		t.Fatal(err)
	}
	firstPasswd := readFile(t, passwdFile)
	firstGroup := readFile(t, groupFile)
	if err := ensureUser(1001, 1001); err != nil {
		t.Fatal(err)
	}
	if readFile(t, passwdFile) != firstPasswd || readFile(t, groupFile) != firstGroup {
		t.Fatal("repeated --ensure-user rewrote passwd or group")
	}
}

func TestEnsureUserUIDAlreadyExists(t *testing.T) {
	redirectNSS(t)
	origPasswd := "root:x:0:0:root:/root:/bin/sh\nnode:x:1000:1000::/home/node:/bin/sh\n"
	if err := os.WriteFile(passwdFile, []byte(origPasswd), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(groupFile, []byte("root:x:0:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureUser(1000, 2000); err != nil {
		t.Fatal(err)
	}
	if readFile(t, passwdFile) != origPasswd {
		t.Fatal("existing uid must not rewrite passwd")
	}
	if !strings.Contains(readFile(t, groupFile), "agent:x:2000:\n") {
		t.Fatalf("missing gid should still be added: %q", readFile(t, groupFile))
	}
}

func TestEnsureUserGIDAlreadyExists(t *testing.T) {
	redirectNSS(t)
	origGroup := "root:x:0:\nnode:x:1000:\n"
	if err := os.WriteFile(passwdFile, []byte("root:x:0:0:root:/root:/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(groupFile, []byte(origGroup), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureUser(2000, 1000); err != nil {
		t.Fatal(err)
	}
	if readFile(t, groupFile) != origGroup {
		t.Fatal("existing gid must not rewrite group")
	}
	if !strings.Contains(readFile(t, passwdFile), "agent:x:2000:1000::/home/agent:/bin/sh\n") {
		t.Fatalf("missing uid should still be added: %q", readFile(t, passwdFile))
	}
}

func TestEnsureUserNameConflict(t *testing.T) {
	redirectNSS(t)
	if err := os.WriteFile(passwdFile, []byte("root:x:0:0:root:/root:/bin/sh\nagent:x:50:50::/home/other:/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(groupFile, []byte("root:x:0:\nagent:x:50:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureUser(1001, 1001); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, passwdFile), "agent-1001:x:1001:1001::/home/agent:/bin/sh\n") {
		t.Fatalf("passwd = %q", readFile(t, passwdFile))
	}
	if !strings.Contains(readFile(t, groupFile), "agent-1001:x:1001:\n") {
		t.Fatalf("group = %q", readFile(t, groupFile))
	}
}

func TestEnsureUserMainRejectsNonIntegers(t *testing.T) {
	if code := ensureUserMain("x", "1"); code != 90 {
		t.Fatalf("invalid uid exit = %d", code)
	}
	if code := ensureUserMain("1", "-1"); code != 90 {
		t.Fatalf("negative gid exit = %d", code)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
