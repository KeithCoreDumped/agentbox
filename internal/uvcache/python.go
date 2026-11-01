package uvcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/KeithCoreDumped/agentbox/internal/mountspec"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// PythonLabel records the host uv managed-Python directory that a uv = true
// container mounts read-only at the same path. It is fixed at creation and is
// not part of the grant digest: `uv python dir` depends on the launching
// environment. Configuration, mount checks and diagnostics use only this value.
const PythonLabel = "agentbox.uv-python"

var pythonDirCommand = func(uv, dir string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, uv, "python", "dir")
	// A fixed empty directory: workspace project files are container-writable
	// and must not select a host directory to mount.
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// ResolvePythonDir asks the host uv for its effective managed-Python directory
// (UV_PYTHON_INSTALL_DIR, XDG_DATA_HOME or the default) without creating it.
func ResolvePythonDir(uv string) (string, error) {
	if uv == "" {
		return "", errors.New("host uv not found")
	}
	if err := os.MkdirAll(paths.EmptyDir(), 0o755); err != nil {
		return "", err
	}
	out, err := pythonDirCommand(uv, paths.EmptyDir())
	if err != nil {
		return "", fmt.Errorf("host uv python dir: %w", err)
	}
	dir := strings.TrimSpace(string(out))
	if err := ValidPythonDir(dir); err != nil {
		return "", err
	}
	return filepath.Clean(dir), nil
}

// ValidPythonDir rejects values that cannot be mounted at the same path.
// uv prints UV_PYTHON_INSTALL_DIR literally, so relative or `~` values fail.
func ValidPythonDir(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" {
		return fmt.Errorf("host uv python dir %q must be an absolute directory other than /", dir)
	}
	if strings.ContainsAny(dir, ",\"") || strings.IndexFunc(dir, unicode.IsControl) >= 0 {
		return fmt.Errorf("host uv python dir %q contains characters unsupported in a mount specification", dir)
	}
	for _, p := range []string{"/proc", "/sys", "/dev", "/run", "/etc"} {
		if containsPath(p, dir) || containsPath(dir, p) {
			return fmt.Errorf("host uv python dir %s overlaps system directory %s", dir, p)
		}
	}
	return nil
}

// DefaultPythonDir is where container uv looks without UV_PYTHON_INSTALL_DIR
// or XDG_DATA_HOME; the container HOME has the host HOME's path.
func DefaultPythonDir(home string) string {
	return filepath.Join(home, ".local", "share", "uv", "python")
}

// EnsurePythonDir creates a missing directory as the host user, so the
// read-only bind source exists and later host installs are visible.
func EnsurePythonDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("host uv python dir %s is not a directory", dir)
	}
	return nil
}

func PythonMountSpec(dir string) string {
	return mountspec.Bind(dir, dir, true)
}

// CheckPythonOverlap rejects a directory that contains HOME or overlaps another
// bind mount; nesting inside the HOME volume is the expected default.
func CheckPythonOverlap(dir, home string, binds []string) error {
	if containsPath(dir, home) {
		return fmt.Errorf("host uv python dir %s contains HOME %s; set UV_PYTHON_INSTALL_DIR to a dedicated directory", dir, home)
	}
	for _, b := range binds {
		b = filepath.Clean(b)
		if containsPath(dir, b) || containsPath(b, dir) {
			return fmt.Errorf("host uv python dir %s overlaps agentbox mount %s; set UV_PYTHON_INSTALL_DIR outside it", dir, b)
		}
	}
	return nil
}
