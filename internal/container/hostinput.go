package container

import (
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// HostInput builds the host-input trust boundary for a session. Docker
// identifies the live and retained run layouts before snapshots are read.
func HostInput() *hostinput.Reader { return hostinput.Deferred(loadHostInput) }

func loadHostInput() *hostinput.Reader {
	entries, err := workspace.Entries()
	if err != nil {
		return hostinput.New(nil, errors.New("cannot read the workspace registry"))
	}
	containers, err := List()
	if err != nil {
		return hostinput.New(nil, errors.New("cannot determine managed container run layouts"))
	}
	return collectHostInput(entries, containers)
}

func collectHostInput(entries map[string]workspace.Entry, containers []Info) *hostinput.Reader {
	roots := make([]string, 0, len(entries)+len(containers)+1)
	roots = append(roots, existingParentCanonical(paths.UVCacheDir()))
	for root := range entries {
		roots = append(roots, root)
	}
	runDirs := make(map[string]bool, len(containers))
	for _, c := range containers {
		if !c.SplitRun() {
			return hostinput.New(nil, errors.New("a managed container uses the old run layout; run agentbox upgrade --all"))
		}
		if root := c.Workspace(); root != "" {
			roots = append(roots, root)
		}
		runDirs[c.RunDir()] = true
	}
	if err := addSplitRunDirs(runDirs); err != nil {
		return hostinput.New(nil, errors.New("cannot read the managed run directory inventory"))
	}
	for dir, attached := range runDirs {
		roots = append(roots, existingParentCanonical(paths.RunRWDir(dir)))
		snap, err := grants.ReadSnapshot(dir)
		if errors.Is(err, fs.ErrNotExist) && !attached {
			// Provisioning writes the snapshot before attaching the run
			// directory to a container.
			continue
		}
		if err != nil {
			return hostinput.New(nil, errors.New("cannot read a managed container grant snapshot"))
		}
		for _, mount := range snap.Mounts {
			if mount.Mode == grants.MountModeRW {
				roots = append(roots, mount.Path)
			}
		}
	}
	for root, entry := range entries {
		mounts, err := grants.ConfiguredWritableMounts(root, entry.Profile, hostinput.New(roots, nil))
		if err != nil {
			return hostinput.New(nil, errors.New("cannot read configured workspace mounts"))
		}
		roots = append(roots, mounts...)
	}
	runBase := existingParentCanonical(paths.RunDir(""))
	return hostinput.NewWithBoundary(roots, nil, func(path string) bool {
		if !sameRunPath(filepath.Base(path), paths.RunRWDirName) {
			return false
		}
		generation := filepath.Dir(path)
		workspace := filepath.Dir(generation)
		parent := filepath.Dir(workspace)
		if !sameRunPath(parent, runBase) {
			return false
		}
		return splitWorkspaceDir(filepath.Base(workspace)) && splitGenerationDir(filepath.Base(generation))
	})
}

func sameRunPath(a, b string) bool {
	if a == b {
		return true
	}
	return runtime.GOOS == "darwin" && strings.EqualFold(norm.NFC.String(a), norm.NFC.String(b))
}

func addSplitRunDirs(dirs map[string]bool) error {
	root := paths.RunDir("")
	workspaces, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, ws := range workspaces {
		id := ws.Name()
		if !ws.IsDir() || !splitWorkspaceDir(id) {
			continue
		}
		gens, err := os.ReadDir(filepath.Join(root, id))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, gen := range gens {
			if !gen.IsDir() || !splitGenerationDir(gen.Name()) {
				continue
			}
			dir := filepath.Join(root, id, gen.Name())
			if dirs[dir] {
				continue
			}
			info, err := os.Lstat(paths.RunRODir(dir))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if info.IsDir() {
				dirs[dir] = false
			}
		}
	}
	return nil
}

// Only resolve the path's parent. The writable root itself might be
// missing, or its name may have been replaced since the mount was made.
func existingParentCanonical(p string) string {
	parent := filepath.Dir(p)
	if canonical, err := workspace.Canonicalize(parent); err == nil {
		return filepath.Join(canonical, filepath.Base(p))
	}
	if parent == p {
		return p
	}
	return filepath.Join(existingParentCanonical(parent), filepath.Base(p))
}

func splitWorkspaceDir(id string) bool {
	if len(id) != 12 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func splitGenerationDir(generation string) bool {
	n, err := strconv.Atoi(generation)
	return err == nil && n > 0 && strconv.Itoa(n) == generation
}
