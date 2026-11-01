package homes

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestEnsureEntryIdempotent(t *testing.T) {
	root := t.TempDir()
	id := workspace.ID("/ws", "default")
	ident := NewIdentity("/ws", "default", id)
	if err := EnsureEntry(root, ident); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, filepath.FromSlash(HomeRel(id)))
	marker := filepath.Join(home, "keep")
	if err := os.WriteFile(marker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureEntry(root, ident); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "x" {
		t.Fatalf("existing HOME data was modified: %v %q", err, b)
	}
}

func TestEnsureEntryRejectsIdentityMismatch(t *testing.T) {
	root := t.TempDir()
	id := workspace.ID("/ws", "default")
	if err := EnsureEntry(root, NewIdentity("/ws", "default", id)); err != nil {
		t.Fatal(err)
	}
	err := EnsureEntry(root, NewIdentity("/other", "default", id))
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(HomeRel(id)), "keep")); err == nil {
		t.Fatal("mismatch path should not have written keep")
	}
}

func TestEnsureEntryRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	id := workspace.ID("/ws", "default")
	homesDir := filepath.Join(root, "homes")
	if err := os.Mkdir(homesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(homesDir, id)); err != nil {
		t.Fatal(err)
	}
	if err := EnsureEntry(root, NewIdentity("/ws", "default", id)); err == nil {
		t.Fatal("symlink entry must fail")
	}
}

func TestListAndRemove(t *testing.T) {
	root := t.TempDir()
	id := workspace.ID("/ws", "default")
	if err := EnsureEntry(root, NewIdentity("/ws", "default", id)); err != nil {
		t.Fatal(err)
	}
	ents, err := ListEntries(root)
	if err != nil || len(ents) != 1 || ents[0].ID != id || !ents[0].Home {
		t.Fatalf("list = %+v %v", ents, err)
	}
	if err := RemoveEntry(root, id); err != nil {
		t.Fatal(err)
	}
	ents, err = ListEntries(root)
	if err != nil || len(ents) != 0 {
		t.Fatalf("after rm list = %+v %v", ents, err)
	}
}

func TestWriteTar(t *testing.T) {
	root := t.TempDir()
	id := workspace.ID("/ws", "default")
	if err := EnsureEntry(root, NewIdentity("/ws", "default", id)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(HomeRel(id)), "note"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("note", filepath.Join(root, filepath.FromSlash(HomeRel(id)), "note-link")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := WriteTar(root, id, &buf); err != nil {
		t.Fatal(err)
	}
	if buf.Len() == 0 {
		t.Fatal("empty tar")
	}
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(other, "homes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractTar(other, bytes.NewReader(buf.Bytes())); err != nil {
		t.Fatal(err)
	}
	link, err := os.Readlink(filepath.Join(other, filepath.FromSlash(HomeRel(id)), "note-link"))
	if err != nil || link != "note" {
		t.Fatalf("restored link = %q, %v", link, err)
	}
}

func TestImportTarConflictAndReplace(t *testing.T) {
	id := workspace.ID("/ws", "default")
	ident := NewIdentity("/ws", "default", id)
	source := t.TempDir()
	target := t.TempDir()
	for _, root := range []string{source, target} {
		if err := EnsureEntry(root, ident); err != nil {
			t.Fatal(err)
		}
	}
	old := filepath.Join(target, filepath.FromSlash(HomeRel(id)), "old")
	if err := os.WriteFile(old, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	newFile := filepath.Join(source, filepath.FromSlash(HomeRel(id)), "new")
	if err := os.WriteFile(newFile, []byte("replacement"), 0o600); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := WriteTar(source, id, &archive); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractTar(target, bytes.NewReader(archive.Bytes())); err == nil {
		t.Fatal("conflicting import should require --replace")
	}
	if data, err := os.ReadFile(old); err != nil || string(data) != "keep" {
		t.Fatalf("conflict removed old HOME: %v %q", err, data)
	}
	otherID := workspace.ID("/other", "default")
	if _, err := ImportTar(target, bytes.NewReader(archive.Bytes()), true, otherID); err == nil {
		t.Fatal("wrong requested ID should fail")
	}
	if _, err := ImportTar(target, bytes.NewReader([]byte("not a tar")), true, id); err == nil {
		t.Fatal("invalid archive should fail")
	}
	if data, err := os.ReadFile(old); err != nil || string(data) != "keep" {
		t.Fatalf("failed replacement removed old HOME: %v %q", err, data)
	}
	if _, err := ImportTar(target, bytes.NewReader(archive.Bytes()), true, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old file was merged into replacement: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(HomeRel(id)), "new")); err != nil || string(data) != "replacement" {
		t.Fatalf("new HOME missing: %v %q", err, data)
	}
}

func TestRestoreVolumeTarValidatesBeforePublishing(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "homes"), 0o755); err != nil {
		t.Fatal(err)
	}
	id := workspace.ID("/ws", "default")
	ident, err := MarshalIdentity(NewIdentity("/ws", "default", id))
	if err != nil {
		t.Fatal(err)
	}
	archive := func(identity []byte) []byte {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, item := range []struct {
			name string
			data []byte
		}{
			{"homes/" + id + "/", nil},
			{"homes/" + id + "/identity.json", identity},
			{"homes/" + id + "/home/", nil},
			{"homes/" + id + "/home/note", []byte("hello")},
		} {
			hdr := &tar.Header{Name: item.name, Mode: 0o600, Size: int64(len(item.data)), Typeflag: tar.TypeReg}
			if strings.HasSuffix(item.name, "/") {
				hdr.Typeflag, hdr.Mode = tar.TypeDir, 0o700
			}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			if len(item.data) > 0 {
				if _, err := tw.Write(item.data); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	bad := []byte(`{"schemaVersion":1,"layout":"shared-volume-subpath-v1","workspace":"/other","profile":"default","workspaceId":"` + id + `"}`)
	if err := RestoreVolumeTar(root, bytes.NewReader(archive(bad))); err == nil {
		t.Fatal("mismatched identity must fail")
	}
	if _, err := os.Lstat(filepath.Join(root, "homes", id)); !os.IsNotExist(err) {
		t.Fatalf("invalid backup was published: %v", err)
	}
	if err := RestoreVolumeTar(root, bytes.NewReader(archive(ident))); err != nil {
		t.Fatal(err)
	}
	if err := RestoreVolumeTar(root, bytes.NewReader(archive(ident))); err == nil {
		t.Fatal("existing ID must not be overwritten")
	}
}

func TestInitRootAcceptsContainerUIDZero(t *testing.T) {
	old := chownRoot
	t.Cleanup(func() { chownRoot = old })
	called := false
	chownRoot = func(path string, uid, gid int) error {
		called = true
		if uid != 0 || gid != 0 {
			t.Fatalf("ownership = %d:%d", uid, gid)
		}
		return nil
	}
	if err := InitRoot(t.TempDir(), 0, 0); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("UID 0 initialization did not set ownership")
	}
	if err := InitRoot(t.TempDir(), -1, 0); err == nil {
		t.Fatal("accepted negative UID")
	}
}

func TestRemoveEntryKeepsIdentityUntilLast(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := t.TempDir()
	id := workspace.ID("/ws", "default")
	if err := EnsureEntry(root, NewIdentity("/ws", "default", id)); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, filepath.FromSlash(HomeRel(id)))
	// Stands in for a mount point dockerd created as root: its child
	// cannot be unlinked by the helper user.
	locked := filepath.Join(home, "abx-px1")
	if err := os.MkdirAll(filepath.Join(locked, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if err := RemoveEntry(root, id); err == nil {
		t.Fatal("RemoveEntry must report the failed unlink")
	}
	ent, err := StatEntry(root, id)
	if err != nil || ent.Error != "" || ent.Identity.WorkspaceID != id {
		t.Fatalf("entry after failed rm = %+v %v; identity must survive", ent, err)
	}
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RemoveEntry(root, id); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(EntryRel(id)))); !os.IsNotExist(err) {
		t.Fatalf("entry still present: %v", err)
	}
}

func TestRemoveEntryDoesNotFollowSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	keep := filepath.Join(outside, "keep")
	if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := workspace.ID("/ws", "default")
	if err := EnsureEntry(root, NewIdentity("/ws", "default", id)); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, filepath.FromSlash(EntryRel(id)), "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := RemoveEntry(root, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("symlink target was followed: %v", err)
	}
}
