//go:build darwin || linux

package platform

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

func stubHostUser(t *testing.T, uid int, name, home string) {
	t.Helper()
	oldUID, oldCurrent, oldHome := getuid, currentUser, userHomeDir
	getuid = func() int { return uid }
	currentUser = func() (*user.User, error) { return &user.User{Username: name}, nil }
	userHomeDir = func() (string, error) { return home, nil }
	t.Cleanup(func() {
		getuid, currentUser, userHomeDir = oldUID, oldCurrent, oldHome
	})
}

func TestHostUser(t *testing.T) {
	home := t.TempDir()
	stubHostUser(t, 1001, "alice", home)
	name, gotHome, err := HostUser()
	if err != nil {
		t.Fatal(err)
	}
	wantHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	if name != "alice" || gotHome != wantHome {
		t.Fatalf("HostUser() = %q, %q; want alice, %q", name, gotHome, wantHome)
	}
}

func TestHostUserRejectsRoot(t *testing.T) {
	stubHostUser(t, 0, "root", "/root")
	if _, _, err := HostUser(); err == nil || !strings.Contains(err.Error(), "must not run as root") {
		t.Fatalf("HostUser error = %v", err)
	}
}

func TestHostUserRejectsInvalidNameAndHome(t *testing.T) {
	for _, tc := range []struct{ name, home string }{
		{"bad name", "/home/alice"},
		{"alice", "relative"},
		{"alice", "/"},
		{"alice", "/tmp/a:b"},
		{"alice", "/tmp/a\nb"},
	} {
		t.Run(tc.name+tc.home, func(t *testing.T) {
			stubHostUser(t, 1001, tc.name, tc.home)
			if _, _, err := HostUser(); err == nil {
				t.Fatal("HostUser accepted invalid name or home")
			}
		})
	}
}

func TestHostUserCanonicalizesSymlink(t *testing.T) {
	home := t.TempDir()
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(home, link); err != nil {
		t.Fatal(err)
	}
	stubHostUser(t, 1001, "alice", link)
	_, got, err := HostUser()
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("HostUser home = %q, want %q", got, want)
	}
}
