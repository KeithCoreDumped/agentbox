package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// cmdSetup links the managed CLI names in the private shim dir to this
// binary and writes the config template once. Installers (make install,
// install.sh) run it after placing the binary; rerunning is safe.
func cmdSetup(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, "usage: agentbox setup")
		return 2
	}
	self, err := os.Executable()
	if err == nil {
		self, err = filepath.EvalSymlinks(self)
	}
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: locate own binary: %v\n", err)
		return 1
	}
	if err := linkShims(paths.ShimDir(), self); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "shims in %s -> %s\n", paths.ShimDir(), self)
	if code := initConfig(filepath.Join(paths.ConfigDir(), "config.toml"), stdout, stderr); code != 0 {
		return code
	}
	if dirIndex(os.Getenv("PATH"), paths.ShimDir()) < 0 {
		fmt.Fprintf(stdout, "Add %s early in your login-shell PATH.\n", paths.ShimDir())
	}
	fmt.Fprintln(stdout, "Next: agentbox doctor, then agentbox manage PATH")
	return 0
}

// linkShims points dir/<cli> at target, replacing only existing symlinks so
// a real CLI placed there by hand is never overwritten.
func linkShims(dir, target string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, name := range managedCLIs {
		link := filepath.Join(dir, name)
		if fi, err := os.Lstat(link); err == nil && fi.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s exists and is not a symlink; move it away and rerun `agentbox setup`", link)
		}
		tmp := link + ".tmp"
		_ = os.Remove(tmp)
		if err := os.Symlink(target, tmp); err != nil {
			return err
		}
		if err := os.Rename(tmp, link); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return nil
}
