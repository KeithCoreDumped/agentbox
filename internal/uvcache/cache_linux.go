//go:build linux

package uvcache

import (
	"errors"
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/overlay"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"golang.org/x/sys/unix"
)

var rootless = func() (bool, error) { return platform.DockerRootless("docker") }
var lookPath = exec.LookPath
var probeMount = mountState
var fuseDevice = "/dev/fuse"
var runCommand = func(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	// fuse-overlayfs daemonizes itself; the launcher must also survive CLI exit.
	cmd.SysProcAttr = platform.DetachAttr()
	log, err := os.OpenFile(filepath.Join(paths.UVCacheDir(), "fuse-overlayfs.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd.Stdout = log
	cmd.Stderr = log
	return cmd.Run()
}

func mountState() (mounted, live bool) {
	p := filepath.Join(paths.UVCacheMountDir(), "merged")
	var st unix.Statfs_t
	err := unix.Statfs(p, &st)
	if errors.Is(err, unix.ENOTCONN) {
		return true, false
	}
	if err != nil || st.Type != 0x65735546 {
		return false, false
	}
	_, err = os.Stat(p)
	return true, err == nil
}
func prerequisites() error {
	ok, err := rootless()
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("uv shared cache requires Linux rootless Docker")
	}
	fi, err := os.Stat(fuseDevice)
	if err != nil {
		return fmt.Errorf("/dev/fuse unavailable: %w", err)
	}
	if fi.Mode()&os.ModeCharDevice == 0 {
		return fmt.Errorf("/dev/fuse is not a character device")
	}
	for _, name := range []string{"fuse-overlayfs", "fusermount3"} {
		if _, err := lookPath(name); err != nil {
			return fmt.Errorf("%s unavailable: install the host FUSE packages", name)
		}
	}
	return nil
}

func Ensure(readers ...*hostinput.Reader) (s State) {
	unlock, err := fslock.Lock(filepath.Join(paths.LocksDir(), "uvcache.lock"))
	if err != nil {
		// Do not mutate a mount without the lifecycle lock. A retained view
		// must instead prevent the caller from starting a managed invocation.
		s.MountRetained, _ = probeMount()
		return unavailable(s, err)
	}
	defer unlock()
	defer func() {
		if !s.Active {
			if err := unmountView(); err != nil {
				s.Reason += "; invalidate cache view: " + err.Error()
				s.MountRetained, _ = probeMount()
			}
		}
	}()
	if err = prerequisites(); err != nil {
		return unavailable(s, err)
	}
	s, err = resolveLower(readers...)
	if err != nil {
		return unavailable(s, err)
	}
	old, _ := readActive()
	_, live := probeMount()
	if live && old.LowerID == s.LowerID && old.Lower == s.Lower {
		s.Active = true
		keepStale(&s)
		return s
	}
	merged := filepath.Join(paths.UVCacheMountDir(), "merged")
	if err = unmountView(); err != nil {
		return unavailable(s, err)
	}
	if err = EnsureRoot(); err != nil {
		return unavailable(s, err)
	}
	upper := filepath.Join(paths.UVCacheDir(), s.LowerID, "upper")
	work := filepath.Join(paths.UVCacheDir(), s.LowerID, "work")
	for _, p := range []string{upper, work} {
		if err = os.MkdirAll(p, 0o700); err != nil {
			return unavailable(s, err)
		}
	}
	if err = restoreWhiteouts(upper); err != nil {
		return unavailable(s, fmt.Errorf("restore upper whiteouts: %w", err))
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s,squash_to_uid=%d,squash_to_gid=%d,timeout=0", s.Lower, upper, work, os.Getuid(), os.Getgid())
	if err = runCommand("fuse-overlayfs", "-o", opts, merged); err != nil {
		return unavailable(s, fmt.Errorf("mount failed: %w; see %s/fuse-overlayfs.log", err, paths.UVCacheDir()))
	}
	for i := 0; i < 20; i++ {
		_, live = probeMount()
		if live {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !live {
		return unavailable(s, fmt.Errorf("FUSE mount did not become live; see %s/fuse-overlayfs.log", paths.UVCacheDir()))
	}
	s.Active = true
	if err = writeActive(s); err != nil {
		return unavailable(s, err)
	}
	keepStale(&s)
	return s
}

// A leftover upper wastes space but cannot affect the active view, so it must
// not unmount a healthy cache. Every later call retries the removal.
func keepStale(s *State) {
	if err := removeStale(s.LowerID); err != nil {
		s.Reason = "remove previous upper: " + err.Error()
	}
}

// Always check the result: a successful helper exit without an unmount must
// not permit mounting over a stale view or reporting safe unavailability.
func unmountView() error {
	mounted, _ := probeMount()
	if !mounted {
		return nil
	}
	merged := filepath.Join(paths.UVCacheMountDir(), "merged")
	if err := runCommand("fusermount3", "-u", "-z", merged); err != nil {
		return fmt.Errorf("unmount failed: %w; see %s", err, paths.UVCacheDir())
	}
	if mounted, _ = probeMount(); mounted {
		return fmt.Errorf("cache view still mounted after unmount; see %s", paths.UVCacheDir())
	}
	return nil
}

// Status only inspects host state. It never mounts, repairs or writes files.
func Status(readers ...*hostinput.Reader) State {
	s, err := resolveLower(readers...)
	if err != nil {
		return unavailable(s, err)
	}
	if err = prerequisites(); err != nil {
		return unavailable(s, err)
	}
	s.Remount = true
	old, err := readActive()
	if err != nil {
		return unavailable(s, fmt.Errorf("no active mount metadata; run a managed session to prepare the cache"))
	}
	_, live := probeMount()
	if !live || old.LowerID != s.LowerID || old.Lower != s.Lower {
		return unavailable(s, fmt.Errorf("mount inactive or host cache changed; run a managed session to remount"))
	}
	s.Remount = false
	s.Active = true
	err = filepath.WalkDir(filepath.Join(paths.UVCacheDir(), s.LowerID, "upper"), func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		fi, e := d.Info()
		if e != nil {
			return e
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			s.UpperBytes += st.Blocks * 512
		} else {
			s.UpperBytes += fi.Size()
		}
		return nil
	})
	var reasons []string
	if err != nil {
		reasons = append(reasons, "upper usage unavailable: "+err.Error())
	}
	// Ensure retries removal silently on every call; doctor surfaces persistent failure.
	if ids, err := staleIDs(s.LowerID); err != nil {
		reasons = append(reasons, "cannot scan previous uppers: "+err.Error())
	} else if len(ids) > 0 {
		reasons = append(reasons, fmt.Sprintf("previous upper not removed: %s under %s; check permissions or remove it manually", strings.Join(ids, ", "), paths.UVCacheDir()))
	}
	s.Reason = strings.Join(reasons, "; ")
	return s
}

func restoreWhiteouts(upper string) error {
	root, err := os.OpenRoot(upper)
	if err != nil {
		return err
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		fi, e := d.Info()
		if e != nil {
			return e
		}
		whiteout := overlay.Whiteout(d.Name(), fi)
		if whiteout {
			return root.Remove(p)
		}
		if !d.IsDir() {
			return nil
		}
		f, e := root.Open(p)
		if e != nil {
			return e
		}
		defer f.Close()
		for _, key := range overlay.OpaqueKeys {
			e = unix.Fremovexattr(int(f.Fd()), key)
			if e != nil && !errors.Is(e, unix.ENODATA) && !errors.Is(e, unix.ENOTSUP) {
				// trusted.* cannot be read by an unprivileged user. If it is visible,
				// however, failure to remove it must prevent a misleading recovery.
				if key == "trusted.overlay.opaque" && errors.Is(e, unix.EPERM) {
					continue
				}
				return e
			}
		}
		return nil
	})
}

// Unmount removes the shared cache view for `agentbox uninstall`; a view
// that is not mounted is not an error.
func Unmount() error { return unmountView() }

// Mounted reports whether the shared cache view is a FUSE mount
// (including a dead one), not merely whether its directory exists.
func Mounted() bool {
	mounted, _ := probeMount()
	return mounted
}
