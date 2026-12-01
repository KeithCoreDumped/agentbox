//go:build darwin || linux

package hostinput

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/KeithCoreDumped/agentbox/internal/testutil"
)

func TestNonRegularInputRejectedBeforeOpen(t *testing.T) {
	root := testutil.CanonicalTempDir(t)
	fifo := filepath.Join(root, "queue")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	r := New([]string{root}, nil)
	r.open = func(*os.Root, string) (*os.File, error) {
		t.Fatal("attempted to open a non-regular input")
		return nil, nil
	}
	// Unix socket names have small platform-specific length limits.
	socketDir, err := os.MkdirTemp("/tmp", "abx-socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socket := filepath.Join(socketDir, "input")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, p := range []string{root, fifo, socket} {
		if _, err := ReadFile(r, p, 1024); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("ReadFile(%s): %v", p, err)
		}
	}
}

func TestInputIdentityChangeRejected(t *testing.T) {
	for _, kind := range []string{"regular", "FIFO"} {
		t.Run(kind, func(t *testing.T) {
			root := testutil.CanonicalTempDir(t)
			path := filepath.Join(root, "input")
			if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			replacement := filepath.Join(root, "replacement")
			var err error
			if kind == "FIFO" {
				err = unix.Mkfifo(replacement, 0600)
			} else {
				err = os.WriteFile(replacement, []byte("replacement"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			r := New([]string{root}, nil)
			r.open = func(root *os.Root, name string) (*os.File, error) {
				if err := root.Rename("replacement", name); err != nil {
					t.Fatal(err)
				}
				return openRegular(root, name)
			}
			if data, err := ReadFile(r, path, 1024); data != nil || err == nil || !strings.Contains(err.Error(), "file changed") {
				t.Fatalf("ReadFile returned %q, %v", data, err)
			}
		})
	}
}

func TestRootOwnedInput(t *testing.T) {
	fixture := os.Getenv("AGENTBOX_TEST_ROOT_OWNED_INPUT")
	if fixture == "" || os.Geteuid() == 0 {
		t.Skip("requires a root-owned test file and a non-root process")
	}
	link := filepath.Join(testutil.CanonicalTempDir(t), "input")
	if err := os.Symlink(fixture, link); err != nil {
		t.Fatal(err)
	}
	if data, err := ReadFile(nil, link, 1024); err != nil || string(data) != "fixture" {
		t.Fatalf("default input returned %q, %v", data, err)
	}
	if _, _, err := (*Reader)(nil).Read(fixture, 1024, Credentials); err == nil || !strings.Contains(err.Error(), "not owned by the current user") {
		t.Fatalf("credential policy returned %v", err)
	}
}
