package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestImportTmpSkipsDeniedDevices(t *testing.T) {
	for _, tc := range []struct {
		name      string
		deviceErr error
		skipped   int64
	}{
		{name: "denied devices", deviceErr: unix.EPERM, skipped: 2},
		{name: "other error", deviceErr: unix.EIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			root, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(root)

			mknod := mknodTmpEntry
			t.Cleanup(func() { mknodTmpEntry = mknod })
			mknodTmpEntry = func(fd int, name string, mode uint32, dev int) error {
				if mode&unix.S_IFMT == unix.S_IFIFO {
					return mknod(fd, name, mode, dev)
				}
				return tc.deviceErr
			}
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			for _, h := range []*tar.Header{
				{Name: "char", Typeflag: tar.TypeChar, Mode: 0600, Uid: os.Getuid(), Gid: os.Getgid()},
				{Name: "block", Typeflag: tar.TypeBlock, Mode: 0600, Uid: os.Getuid(), Gid: os.Getgid()},
				{Name: "pipe", Typeflag: tar.TypeFifo, Mode: 0600, Uid: os.Getuid(), Gid: os.Getgid()},
			} {
				if err := tw.WriteHeader(h); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			var stats tmpStats
			err = importTmp(root, tar.NewReader(&buf), &stats, false)
			if tc.skipped == 0 {
				if !errors.Is(err, tc.deviceErr) {
					t.Fatalf("import error = %v", err)
				}
				return
			}
			if err != nil || stats.SkippedDevices != tc.skipped || stats.Entries != 3 {
				t.Fatalf("import = %+v, %v", stats, err)
			}
			fi, err := os.Lstat(filepath.Join(dir, "pipe"))
			if err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
				t.Fatalf("FIFO = %v, %v", fi, err)
			}
		})
	}
}

// Entries already present in the new container (newer versions kept in the
// snapshot) are skipped and counted; hard links to them are skipped too.
func TestImportTmpKeepsExistingEntries(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "newer"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := unix.Open(dir, unix.O_PATH|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(root)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	write := func(h *tar.Header, body string) {
		h.Uid, h.Gid = os.Getuid(), os.Getgid()
		h.Size = int64(len(body))
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if body != "" {
			tw.Write([]byte(body))
		}
	}
	write(&tar.Header{Name: "newer", Typeflag: tar.TypeReg, Mode: 0o600}, "old")
	write(&tar.Header{Name: "link", Typeflag: tar.TypeLink, Linkname: "newer"}, "")
	write(&tar.Header{Name: "d", Typeflag: tar.TypeDir, Mode: 0o700}, "")
	write(&tar.Header{Name: "d/f", Typeflag: tar.TypeReg, Mode: 0o600}, "f")
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var stats tmpStats
	if err := importTmp(root, tar.NewReader(&buf), &stats, false); err != nil {
		t.Fatal(err)
	}
	if stats.KeptExisting != 2 || stats.Entries != 4 {
		t.Fatalf("stats %+v", stats)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "newer")); string(data) != "new" {
		t.Fatalf("newer file overwritten: %q", data)
	}
	if _, err := os.Lstat(filepath.Join(dir, "link")); !os.IsNotExist(err) {
		t.Fatalf("link to the kept file created: %v", err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "d", "f")); string(data) != "f" {
		t.Fatalf("new file not imported: %q", data)
	}
}
