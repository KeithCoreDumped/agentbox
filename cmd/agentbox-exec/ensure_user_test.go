//go:build darwin || linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func redirectNSS(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	oldPasswd, oldGroup, oldShadow := passwdFile, groupFile, shadowFile
	passwdFile = filepath.Join(dir, "passwd")
	groupFile = filepath.Join(dir, "group")
	shadowFile = filepath.Join(dir, "shadow")
	oldChown := chown
	chown = func(string, int, int) error { return nil }
	t.Cleanup(func() {
		passwdFile, groupFile, shadowFile = oldPasswd, oldGroup, oldShadow
		chown = oldChown
	})
	return dir
}

func writeNSS(t *testing.T, passwd, group string) {
	t.Helper()
	if err := os.WriteFile(passwdFile, []byte(passwd), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(groupFile, []byte(group), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shadowFile, []byte("root:!:20000:0:99999:7:::\n"), 0o640); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureUserAddsPasswdAndGroup(t *testing.T) {
	redirectNSS(t)
	home := filepath.Join(t.TempDir(), "user")
	writeNSS(t, "root:x:0:0:root:/root:/bin/sh\n", "root:x:0:\n")

	// A newly created HOME must need a change of owner even when the
	// runner itself uses UID 1001.
	uid := 1001
	if uid == os.Geteuid() {
		uid++
	}
	const gid = 1001
	var chownUID, chownGID int
	var chownPath string
	chown = func(name string, uid, gid int) error {
		chownPath, chownUID, chownGID = name, uid, gid
		return nil
	}

	if err := ensureUser(uid, gid, "user", home); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, passwdFile), fmt.Sprintf("user:x:%d:%d::%s:/bin/sh\n", uid, gid, home)) {
		t.Fatalf("passwd = %q", readFile(t, passwdFile))
	}
	if !strings.Contains(readFile(t, groupFile), "user:x:1001:\n") {
		t.Fatalf("group = %q", readFile(t, groupFile))
	}
	if !strings.Contains(readFile(t, shadowFile), "user:!:") {
		t.Fatalf("shadow = %q", readFile(t, shadowFile))
	}
	if fi, err := os.Stat(shadowFile); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("shadow mode = %v, err = %v", fi, err)
	}
	if _, err := os.Stat(home); err != nil {
		t.Fatalf("home dir: %v", err)
	}
	if chownPath != home || chownUID != uid || chownGID != gid {
		t.Fatalf("chown(%q, %d, %d)", chownPath, chownUID, chownGID)
	}
}

func TestEnsureUserIdempotent(t *testing.T) {
	redirectNSS(t)
	home := t.TempDir()
	writeNSS(t, "root:x:0:0:root:/root:/bin/sh\n", "root:x:0:\n")
	if err := ensureUser(1001, 1001, "user", home); err != nil {
		t.Fatal(err)
	}
	firstPasswd := readFile(t, passwdFile)
	firstGroup := readFile(t, groupFile)
	firstShadow := readFile(t, shadowFile)
	if err := ensureUser(1001, 1001, "user", home); err != nil {
		t.Fatal(err)
	}
	if readFile(t, passwdFile) != firstPasswd || readFile(t, groupFile) != firstGroup || readFile(t, shadowFile) != firstShadow {
		t.Fatal("repeated --ensure-user rewrote passwd, group, or shadow")
	}
}

func TestEnsureUserRepairsMissingShadowEntry(t *testing.T) {
	redirectNSS(t)
	home := t.TempDir()
	writeNSS(t, "root:x:0:0:root:/root:/bin/sh\nuser:x:1001:1001::"+home+":/bin/sh\n", "root:x:0:\nuser:x:1001:\n")
	if err := ensureUser(1001, 1001, "user", home); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, shadowFile), "user:!:") {
		t.Fatalf("shadow = %q", readFile(t, shadowFile))
	}
}

func TestEnsureUserGIDAlreadyExists(t *testing.T) {
	redirectNSS(t)
	home := t.TempDir()
	origGroup := "root:x:0:\ndialout:x:20:\n"
	writeNSS(t, "root:x:0:0:root:/root:/bin/sh\n", origGroup)
	if err := ensureUser(2000, 20, "user", home); err != nil {
		t.Fatal(err)
	}
	if readFile(t, groupFile) != origGroup {
		t.Fatal("existing gid must not rewrite group")
	}
	if !strings.Contains(readFile(t, passwdFile), "user:x:2000:20::"+home+":/bin/sh\n") {
		t.Fatalf("missing uid should still be added: %q", readFile(t, passwdFile))
	}
}

func TestEnsureUserUIDMismatch(t *testing.T) {
	redirectNSS(t)
	home := t.TempDir()
	writeNSS(t, "root:x:0:0:root:/root:/bin/sh\nnode:x:1000:1000::/home/node:/bin/sh\n", "root:x:0:\n")
	err := ensureUser(1000, 1000, "user", home)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureUserHomeMismatch(t *testing.T) {
	redirectNSS(t)
	home := t.TempDir()
	writeNSS(t, "root:x:0:0:root:/root:/bin/sh\nuser:x:1000:1000::/home/old:/bin/sh\n", "root:x:0:\n")
	err := ensureUser(1000, 1000, "user", home)
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureUserNameTaken(t *testing.T) {
	redirectNSS(t)
	home := t.TempDir()
	writeNSS(t, "root:x:0:0:root:/root:/bin/sh\nuser:x:50:50::/home/other:/bin/sh\n", "root:x:0:\n")
	err := ensureUser(1001, 1001, "user", home)
	if err == nil || !strings.Contains(err.Error(), "username") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureUserGroupNameTaken(t *testing.T) {
	redirectNSS(t)
	home := t.TempDir()
	writeNSS(t, "root:x:0:0:root:/root:/bin/sh\n", "root:x:0:\nuser:x:50:\n")
	err := ensureUser(1001, 1001, "user", home)
	if err == nil || !strings.Contains(err.Error(), "group name") {
		t.Fatalf("err = %v", err)
	}
}

func TestEnsureUserSkipsChownWhenOwnerMatches(t *testing.T) {
	redirectNSS(t)
	home := t.TempDir()
	writeNSS(t, "root:x:0:0:root:/root:/bin/sh\n", "root:x:0:\n")
	called := false
	chown = func(string, int, int) error {
		called = true
		return nil
	}
	if err := ensureUser(os.Getuid(), os.Getgid(), "user", home); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("chown must not run when home already has the target owner")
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

func TestEnsureUserMainRejectsUserHome(t *testing.T) {
	t.Setenv("USER", "user")
	t.Setenv("HOME", "/home/user")
	old := geteuid
	geteuid = func() int { return 0 }
	t.Cleanup(func() { geteuid = old })

	t.Setenv("USER", "")
	if code := ensureUserMain("1", "1"); code != 90 {
		t.Fatalf("empty USER exit = %d", code)
	}
	t.Setenv("USER", "bad name")
	if code := ensureUserMain("1", "1"); code != 90 {
		t.Fatalf("invalid USER exit = %d", code)
	}
	t.Setenv("USER", "user")
	t.Setenv("HOME", "")
	if code := ensureUserMain("1", "1"); code != 90 {
		t.Fatalf("empty HOME exit = %d", code)
	}
	t.Setenv("HOME", "/")
	if code := ensureUserMain("1", "1"); code != 90 {
		t.Fatalf("HOME=/ exit = %d", code)
	}
	t.Setenv("HOME", "relative")
	if code := ensureUserMain("1", "1"); code != 90 {
		t.Fatalf("relative HOME exit = %d", code)
	}
	t.Setenv("HOME", "/home/x:y")
	if code := ensureUserMain("1", "1"); code != 90 {
		t.Fatalf("HOME with colon exit = %d", code)
	}
	t.Setenv("HOME", "/home/x\ny")
	if code := ensureUserMain("1", "1"); code != 90 {
		t.Fatalf("HOME with newline exit = %d", code)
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

func TestEnsureRootlessUser(t *testing.T) {
	redirectNSS(t)
	home := filepath.Join(t.TempDir(), "alice")
	original := "root:x:0:0:root:/root:/bin/bash\nnode:x:1000:1000::/home/node:/bin/sh\n"
	writeNSS(t, original, "root:x:0:\n")
	if err := ensureUser(0, 0, "alice", home); err != nil {
		t.Fatal(err)
	}
	passwd := readFile(t, passwdFile)
	if passwd != "alice:x:0:0::"+home+":/bin/sh\n"+original {
		t.Fatalf("passwd = %q", passwd)
	}
	shadow := readFile(t, shadowFile)
	if !strings.Contains(shadow, "alice:!:") {
		t.Fatalf("shadow = %q", shadow)
	}
	if err := ensureUser(0, 0, "alice", home); err != nil {
		t.Fatal(err)
	}
	if passwd != readFile(t, passwdFile) || shadow != readFile(t, shadowFile) {
		t.Fatal("UID 0 setup not idempotent")
	}
	for _, tc := range []struct{ name, home string }{{"bob", home}, {"alice", home + "-other"}, {"root", "/root"}} {
		if err := ensureUser(0, 0, tc.name, tc.home); err == nil {
			t.Fatalf("accepted conflicting identity %s:%s", tc.name, tc.home)
		}
		if passwd != readFile(t, passwdFile) {
			t.Fatal("conflict changed passwd")
		}
	}
}
