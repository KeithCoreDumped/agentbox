//go:build darwin || linux

package hostinput

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/testutil"
)

// The container replaces entries of its writable root between the Lstat
// check and the open. The real openRegular runs after the swap, so these
// cases exercise os.Root and O_NOFOLLOW rather than a stub.
func TestOpenStageSwapToLinkRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		// swap mutates root after the Lstat check. wantOpenErr records
		// whether os.Root/O_NOFOLLOW itself must refuse the open.
		swap        func(t *testing.T, root, inside, outside string)
		wantOpenErr bool
	}{
		{
			name: "final file to outside symlink",
			swap: func(t *testing.T, root, _, outside string) {
				replace(t, filepath.Join(root, "sub", "input"), func(p string) error {
					return os.Symlink(filepath.Join(outside, "secret"), p)
				})
			},
			wantOpenErr: true,
		},
		{
			name: "final file to relative escaping symlink",
			swap: func(t *testing.T, root, _, outside string) {
				rel, err := filepath.Rel(filepath.Join(root, "sub"), filepath.Join(outside, "secret"))
				if err != nil {
					t.Fatal(err)
				}
				replace(t, filepath.Join(root, "sub", "input"), func(p string) error { return os.Symlink(rel, p) })
			},
			wantOpenErr: true,
		},
		{
			name: "intermediate directory to outside symlink",
			swap: func(t *testing.T, root, _, outside string) {
				if err := os.Rename(filepath.Join(root, "sub"), filepath.Join(root, "sub.old")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(root, "sub")); err != nil {
					t.Fatal(err)
				}
			},
			wantOpenErr: true,
		},
		{
			name: "intermediate directory to relative escaping symlink",
			swap: func(t *testing.T, root, _, outside string) {
				rel, err := filepath.Rel(root, outside)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(filepath.Join(root, "sub"), filepath.Join(root, "sub.old")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(rel, filepath.Join(root, "sub")); err != nil {
					t.Fatal(err)
				}
			},
			wantOpenErr: true,
		},
		{
			name: "final file to absolute symlink inside root",
			swap: func(t *testing.T, root, inside, _ string) {
				replace(t, filepath.Join(root, "sub", "input"), func(p string) error { return os.Symlink(inside, p) })
			},
			wantOpenErr: true,
		},
		{
			name: "intermediate directory to absolute symlink inside root",
			swap: func(t *testing.T, root, inside, _ string) {
				if err := os.Rename(filepath.Join(root, "sub"), filepath.Join(root, "sub.old")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Dir(inside), filepath.Join(root, "sub")); err != nil {
					t.Fatal(err)
				}
			},
			wantOpenErr: true,
		},
		{
			// os.Root may follow a relative link that stays inside the root;
			// the dev/ino check must then reject the different file.
			name: "intermediate directory to relative symlink inside root",
			swap: func(t *testing.T, root, inside, _ string) {
				if err := os.Rename(filepath.Join(root, "sub"), filepath.Join(root, "sub.old")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Base(filepath.Dir(inside)), filepath.Join(root, "sub")); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := testutil.CanonicalTempDir(t)
			outside := testutil.CanonicalTempDir(t)
			if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("OUTSIDE-CONTENT"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(outside, "input"), []byte("OUTSIDE-CONTENT"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(root, "sub"), 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "sub", "input")
			if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(root, "other"), 0700); err != nil {
				t.Fatal(err)
			}
			inside := filepath.Join(root, "other", "input")
			if err := os.WriteFile(inside, []byte("INSIDE-OTHER"), 0600); err != nil {
				t.Fatal(err)
			}
			r := New([]string{root}, nil)
			called := false
			var openErr error
			r.open = func(or *os.Root, name string) (*os.File, error) {
				called = true
				if or == nil || name != "sub/input" {
					t.Fatalf("open(%v, %q): expected a root-relative open", or, name)
				}
				tc.swap(t, root, inside, outside)
				f, err := openRegular(or, name)
				openErr = err
				return f, err
			}
			data, err := ReadFile(r, path, 1024)
			if !called {
				t.Fatalf("open hook not reached: %v", err)
			}
			if err == nil || data != nil {
				t.Fatalf("ReadFile = %q, %v", data, err)
			}
			if tc.wantOpenErr && openErr == nil {
				t.Fatal("os.Root/O_NOFOLLOW opened the swapped path")
			}
			msg := err.Error()
			if !strings.Contains(msg, path) || !strings.Contains(msg, "file changed") {
				t.Fatalf("error lacks declared path or reason: %v", err)
			}
			for _, leak := range []string{outside, inside, "OUTSIDE-CONTENT", "INSIDE-OTHER"} {
				if strings.Contains(msg, leak) {
					t.Fatalf("error contains %q: %v", leak, err)
				}
			}
		})
	}
}

func replace(t *testing.T, path string, create func(string) error) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := create(path); err != nil {
		t.Fatal(err)
	}
}
