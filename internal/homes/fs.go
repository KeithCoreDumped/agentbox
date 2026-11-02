package homes

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

const (
	homePerm = 0o700
	dirPerm  = 0o755
	filePerm = 0o600
	maxWalk  = 100000
)

var chownRoot = os.Chown

// InitRoot prepares the only shared directory in a new volume. The
// volume mountpoint belongs to root on Docker's local driver, so this
// operation runs once as root; workspace entries are still created by
// the host UID in separate helper invocations.
func InitRoot(root string, uid, gid int) error {
	if err := validateRoot(root); err != nil {
		return err
	}
	if uid < 0 || gid < 0 {
		return fmt.Errorf("invalid host uid or gid")
	}
	homesDir := filepath.Join(root, "homes")
	if err := os.Mkdir(homesDir, dirPerm); err == nil {
		return chownRoot(homesDir, uid, gid)
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := mustDirNoSymlink(homesDir); err != nil {
		return err
	}
	fi, err := os.Lstat(homesDir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(uid) || st.Gid != uint32(gid) {
		return fmt.Errorf("homes/ is not owned by host uid %d gid %d", uid, gid)
	}
	return nil
}

// EnsureEntry creates homes/<id>/home and identity.json under volume
// root. Existing HOME data is never deleted.
func EnsureEntry(root string, ident Identity) error {
	if err := validateRoot(root); err != nil {
		return err
	}
	if !ValidID(ident.WorkspaceID) {
		return fmt.Errorf("workspace id is not valid")
	}
	if err := ident.Check(NewIdentity(ident.Workspace, ident.Profile, ident.WorkspaceID)); err != nil {
		return err
	}
	id := ident.WorkspaceID
	homesDir := filepath.Join(root, "homes")
	if err := mkdirNoSymlink(homesDir, dirPerm); err != nil {
		return err
	}
	entry := filepath.Join(root, filepath.FromSlash(EntryRel(id)))
	if err := mkdirNoSymlink(entry, homePerm); err != nil {
		return err
	}
	if err := writeIdentity(filepath.Join(root, filepath.FromSlash(IdentityRel(id))), ident); err != nil {
		return err
	}
	home := filepath.Join(root, filepath.FromSlash(HomeRel(id)))
	return mkdirNoSymlink(home, homePerm)
}

func writeIdentity(path string, ident Identity) error {
	fi, err := os.Lstat(path)
	if err == nil {
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		got, err := ParseIdentity(data)
		if err != nil {
			return fmt.Errorf("existing identity.json is unreadable; leaving HOME data untouched: %w", err)
		}
		if err := got.Check(ident); err != nil {
			return fmt.Errorf("existing identity.json does not match; leaving HOME data untouched: %w", err)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	data, err := MarshalIdentity(ident)
	if err != nil {
		return err
	}
	return writeNewFile(path, data, filePerm)
}

func writeNewFile(path string, data []byte, perm fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// StatEntry reports one homes/<id> directory.
func StatEntry(root, id string) (Entry, error) {
	if err := validateRoot(root); err != nil {
		return Entry{}, err
	}
	if !ValidID(id) {
		return Entry{}, fmt.Errorf("workspace id is not valid")
	}
	return readEntry(root, id)
}

// ListEntries enumerates homes/* that look like workspace IDs.
func ListEntries(root string) ([]Entry, error) {
	if err := validateRoot(root); err != nil {
		return nil, err
	}
	homesDir := filepath.Join(root, "homes")
	if err := mustDirNoSymlink(homesDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	listing, err := os.ReadDir(homesDir)
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, e := range listing {
		if !ValidID(e.Name()) {
			continue
		}
		ent, err := readEntry(root, e.Name())
		if err != nil {
			out = append(out, Entry{ID: e.Name(), Error: err.Error()})
			continue
		}
		out = append(out, ent)
	}
	return out, nil
}

func readEntry(root, id string) (Entry, error) {
	ent := Entry{ID: id}
	entry := filepath.Join(root, filepath.FromSlash(EntryRel(id)))
	if err := mustDirNoSymlink(entry); err != nil {
		return ent, err
	}
	identPath := filepath.Join(root, filepath.FromSlash(IdentityRel(id)))
	identInfo, err := os.Lstat(identPath)
	if err != nil || !identInfo.Mode().IsRegular() {
		ent.Error = "identity.json is missing or is not a regular file"
		return ent, nil
	}
	data, err := os.ReadFile(identPath)
	if err != nil {
		ent.Error = "identity.json: " + err.Error()
		return ent, nil
	}
	ident, err := ParseIdentity(data)
	if err != nil {
		ent.Error = err.Error()
		return ent, nil
	}
	if ident.WorkspaceID != id || workspace.ID(ident.Workspace, ident.Profile) != id {
		ent.Error = "identity.json workspaceId does not match workspace, profile or directory name"
		ent.Identity = ident
		return ent, nil
	}
	ent.Identity = ident
	home := filepath.Join(root, filepath.FromSlash(HomeRel(id)))
	if err := mustDirNoSymlink(home); err == nil {
		ent.Home = true
		ent.Bytes = dirBytes(home)
	}
	return ent, nil
}

// RemoveEntry deletes only homes/<id>. It refuses to run if home/ is
// missing identity, if the directory name is not a workspace id, or if
// the path escapes the volume. identity.json is removed last so a failed
// deletion leaves an entry that `unmanage --id` can still identify and retry.
func RemoveEntry(root, id string) error {
	if err := validateRoot(root); err != nil {
		return err
	}
	if !ValidID(id) {
		return fmt.Errorf("workspace id is not valid")
	}
	entry := filepath.Join(root, filepath.FromSlash(EntryRel(id)))
	if err := mustDirNoSymlink(entry); err != nil {
		return err
	}
	if filepath.Base(entry) != id {
		return fmt.Errorf("refusing to remove %s", entry)
	}
	ent, err := readEntry(root, id)
	if err != nil {
		return err
	}
	if ent.Error != "" {
		return fmt.Errorf("HOME %s identity is invalid: %s", ShortID(id), ent.Error)
	}
	if ent.Identity.WorkspaceID != id {
		return fmt.Errorf("HOME %s identity does not match directory", ShortID(id))
	}
	children, err := os.ReadDir(entry)
	if err != nil {
		return err
	}
	for _, c := range children {
		if c.Name() == identityName {
			continue
		}
		// RemoveAll unlinks symlinks instead of following them.
		if err := os.RemoveAll(filepath.Join(entry, c.Name())); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(entry, identityName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Remove(entry)
}

func safeRel(rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	rel = strings.ReplaceAll(rel, "\\", "/")
	if rel == "" || strings.HasPrefix(rel, "/") {
		return "", fmt.Errorf("path %q is not relative", rel)
	}
	clean := pathClean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path %q escapes the HOME", rel)
	}
	for _, p := range strings.Split(clean, "/") {
		if p == ".." {
			return "", fmt.Errorf("path %q escapes the HOME", rel)
		}
	}
	return clean, nil
}

func pathClean(rel string) string {
	parts := strings.Split(rel, "/")
	var out []string
	for _, p := range parts {
		switch p {
		case "", ".":
		case "..":
			if len(out) > 0 {
				out = out[:len(out)-1]
			} else {
				out = append(out, "..")
			}
		default:
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return "."
	}
	return strings.Join(out, "/")
}

// WriteTar archives homes/<id> (identity + home) to w.
func WriteTar(root, id string, w io.Writer) error {
	if err := validateRoot(root); err != nil {
		return err
	}
	if !ValidID(id) {
		return fmt.Errorf("workspace id is not valid")
	}
	entry := filepath.Join(root, filepath.FromSlash(EntryRel(id)))
	if err := mustDirNoSymlink(entry); err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	defer tw.Close()
	base := id
	return filepath.WalkDir(entry, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(entry, p)
		if err != nil {
			return err
		}
		name := base
		if rel != "." {
			name = filepath.ToSlash(filepath.Join(base, rel))
		} else {
			name = base + "/"
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		if d.Type()&os.ModeSymlink != 0 {
			link, err = os.Readlink(p)
			if err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = name
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, f)
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
}

// ExtractTar imports one workspace without replacing an existing HOME.
func ExtractTar(root string, r io.Reader) (string, error) {
	return ImportTar(root, r, false, "")
}

// ImportTar validates an archive in a private staging directory before
// publishing it. replace swaps the complete HOME; it never merges files.
func ImportTar(root string, r io.Reader, replace bool, expectedID string) (string, error) {
	if expectedID != "" && !ValidID(expectedID) {
		return "", fmt.Errorf("expected workspace id is invalid")
	}
	if err := validateRoot(root); err != nil {
		return "", err
	}
	homesDir := filepath.Join(root, "homes")
	if err := mustDirNoSymlink(homesDir); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(homesDir, ".import-")
	if err != nil {
		return "", err
	}
	preserveStage := false
	defer func() {
		if !preserveStage {
			_ = os.RemoveAll(stage)
		}
	}()
	if err := os.Mkdir(filepath.Join(stage, "homes"), homePerm); err != nil {
		return "", err
	}
	id, err := extractTarInto(stage, r)
	if err != nil {
		return id, err
	}
	if expectedID != "" && id != expectedID {
		return id, fmt.Errorf("archive workspace id %s does not match requested id %s", ShortID(id), ShortID(expectedID))
	}
	staged := filepath.Join(stage, "homes", id)
	dest := filepath.Join(homesDir, id)
	if _, err := os.Lstat(dest); err == nil {
		if !replace {
			return id, fmt.Errorf("HOME %s already exists; pass --replace to replace its entire HOME", ShortID(id))
		}
		current, err := readEntry(root, id)
		if err != nil || current.Error != "" || !current.Home {
			return id, fmt.Errorf("HOME %s is invalid; refusing to replace", ShortID(id))
		}
		incoming, err := readEntry(stage, id)
		if err != nil || incoming.Error != "" || !incoming.Home || incoming.Identity.Check(current.Identity) != nil {
			return id, fmt.Errorf("HOME %s identity differs; refusing to replace", ShortID(id))
		}
		backup := filepath.Join(stage, "previous")
		if err := os.Rename(dest, backup); err != nil {
			return id, err
		}
		if err := os.Rename(staged, dest); err != nil {
			if rollbackErr := os.Rename(backup, dest); rollbackErr != nil {
				preserveStage = true
				return id, fmt.Errorf("publishing imported HOME: %w; restoring previous HOME: %v; previous data remains at %s", err, rollbackErr, backup)
			}
			return id, err
		}
		return id, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return id, err
	}
	return id, os.Rename(staged, dest)
}

func extractTarInto(root string, r io.Reader) (id string, err error) {
	if err := validateRoot(root); err != nil {
		return "", err
	}
	tr := tar.NewReader(r)
	var dest string
	var extracted string
	var links []pendingLink
	defer func() {
		if err != nil && dest != "" {
			_ = os.RemoveAll(dest)
		}
	}()
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return extracted, err
		}
		name := filepath.ToSlash(hdr.Name)
		name = strings.TrimPrefix(name, "./")
		parts := strings.SplitN(name, "/", 2)
		if len(parts) == 0 || !ValidID(parts[0]) {
			return extracted, fmt.Errorf("archive entry %q is not a workspace home", hdr.Name)
		}
		if extracted != "" && parts[0] != extracted {
			return extracted, fmt.Errorf("archive contains more than one workspace id")
		}
		extracted = parts[0]
		if dest == "" {
			dest = filepath.Join(root, filepath.FromSlash(EntryRel(extracted)))
			if _, err := os.Lstat(dest); err == nil {
				return extracted, fmt.Errorf("HOME %s already exists; not overwriting", ShortID(extracted))
			} else if !errors.Is(err, fs.ErrNotExist) {
				return extracted, err
			}
		}
		rel := "."
		if len(parts) == 2 && parts[1] != "" {
			clean, err := safeRel(parts[1])
			if err != nil {
				return extracted, err
			}
			rel = clean
		}
		target := dest
		if rel != "." {
			target = filepath.Join(dest, filepath.FromSlash(rel))
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := mkdirNoSymlink(target, homePerm); err != nil {
				return extracted, err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), homePerm); err != nil {
				return extracted, err
			}
			if hdr.Size < 0 {
				return extracted, fmt.Errorf("%s has invalid size", hdr.Name)
			}
			f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
			if err != nil {
				return extracted, err
			}
			_, copyErr := io.CopyN(f, tr, hdr.Size)
			closeErr := f.Close()
			if copyErr != nil {
				return extracted, copyErr
			}
			if closeErr != nil {
				return extracted, closeErr
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), homePerm); err != nil {
				return extracted, err
			}
			links = append(links, pendingLink{target, hdr.Linkname})
		default:
			return extracted, fmt.Errorf("archive entry %q has unsupported type", hdr.Name)
		}
	}
	if extracted == "" {
		return "", fmt.Errorf("archive is empty")
	}
	if err := createPendingLinks(links); err != nil {
		return extracted, err
	}
	ent, statErr := readEntry(root, extracted)
	if statErr != nil {
		return extracted, statErr
	}
	if ent.Error != "" || !ent.Home {
		return extracted, fmt.Errorf("archive has invalid identity or HOME: %s", ent.Error)
	}
	return extracted, nil
}

// RestoreVolumeTar extracts a whole-volume backup into staging, checks
// every identity, and publishes only when none of the IDs already exist.
func RestoreVolumeTar(root string, r io.Reader) error {
	if err := validateRoot(root); err != nil {
		return err
	}
	homesDir := filepath.Join(root, "homes")
	if err := mustDirNoSymlink(homesDir); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(homesDir, ".restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := os.Mkdir(filepath.Join(stage, "homes"), homePerm); err != nil {
		return err
	}
	tr := tar.NewReader(r)
	ids := map[string]bool{}
	var links []pendingLink
	count := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		count++
		if count > maxWalk {
			return fmt.Errorf("backup has too many entries")
		}
		name := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
		name = strings.TrimSuffix(name, "/")
		if name == "." || name == "" || name == "homes" {
			if hdr.Typeflag != tar.TypeDir {
				return fmt.Errorf("archive entry %q is not a directory", hdr.Name)
			}
			continue
		}
		if !strings.HasPrefix(name, "homes/") {
			return fmt.Errorf("archive entry %q is outside homes/", hdr.Name)
		}
		rel, err := safeRel(strings.TrimPrefix(name, "homes/"))
		if err != nil || rel != strings.TrimPrefix(name, "homes/") {
			return fmt.Errorf("archive entry %q has an unsafe path", hdr.Name)
		}
		parts := strings.SplitN(rel, "/", 2)
		if !ValidID(parts[0]) {
			return fmt.Errorf("archive entry %q has an invalid workspace ID", hdr.Name)
		}
		ids[parts[0]] = true
		target := filepath.Join(stage, "homes", filepath.FromSlash(rel))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := mkdirNoSymlink(target, homePerm); err != nil {
				return err
			}
		case tar.TypeReg:
			if hdr.Size < 0 {
				return fmt.Errorf("archive entry %q has invalid size", hdr.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), homePerm); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
			if err != nil {
				return err
			}
			_, copyErr := io.CopyN(f, tr, hdr.Size)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), homePerm); err != nil {
				return err
			}
			links = append(links, pendingLink{target, hdr.Linkname})
		default:
			return fmt.Errorf("archive entry %q has unsupported type", hdr.Name)
		}
	}
	if len(ids) == 0 {
		return fmt.Errorf("backup has no workspace homes")
	}
	if err := createPendingLinks(links); err != nil {
		return err
	}
	for id := range ids {
		ent, err := readEntry(stage, id)
		if err != nil || ent.Error != "" || !ent.Home {
			return fmt.Errorf("backup HOME %s has invalid identity or HOME", ShortID(id))
		}
		dest := filepath.Join(homesDir, id)
		if _, err := os.Lstat(dest); err == nil {
			return fmt.Errorf("HOME %s already exists; not overwriting", ShortID(id))
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	for id := range ids {
		if err := os.Rename(filepath.Join(stage, "homes", id), filepath.Join(homesDir, id)); err != nil {
			return err
		}
	}
	return nil
}

type pendingLink struct{ target, link string }

func createPendingLinks(links []pendingLink) error {
	sort.Slice(links, func(i, j int) bool { return len(links[i].target) > len(links[j].target) })
	for _, l := range links {
		if l.link == "" {
			return fmt.Errorf("archive has an empty symlink target")
		}
		if err := os.Symlink(l.link, l.target); err != nil {
			return err
		}
	}
	return nil
}

func validateRoot(root string) error {
	if !filepath.IsAbs(root) {
		return fmt.Errorf("volume root %q is not absolute", root)
	}
	return mustDirNoSymlink(root)
}

func mkdirNoSymlink(path string, perm fs.FileMode) error {
	if err := os.MkdirAll(path, perm); err != nil {
		return err
	}
	return mustDirNoSymlink(path)
}

func mustDirNoSymlink(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink", path)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	return nil
}

func dirBytes(root string) int64 {
	var n int64
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			n += info.Size()
		}
		return nil
	})
	return n
}
