package container

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Availability of a venv interpreter on one side.
const (
	VenvUsable   = "usable"
	VenvMissing  = "missing"
	VenvUnknown  = "unknown"
	maxVenvCount = 32
)

// VenvReport describes one workspace-root `.venv*` environment (plan 261029 §3.3).
// All strings come from the container-writable workspace; print them sanitized.
type VenvReport struct {
	Name        string
	Interpreter string // bin/python link target, or pyvenv.cfg home
	Version     string // pyvenv.cfg version_info or version
	Location    string // host-python, workspace, home or system (plan §2)
	Host        string
	Container   string
}

// Portable reports an interpreter both sides can start.
func (v VenvReport) Portable() bool { return v.Host == VenvUsable && v.Container == VenvUsable }

// Minor is the x.y version to rebuild with, or "".
func (v VenvReport) Minor() string {
	parts := strings.SplitN(v.Version, ".", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return parts[0] + "." + parts[1]
}

// containerExecutable reports whether path is executable inside a running
// container. Only the printed word is trusted, never other output.
var containerExecutable = func(c Info, path string) string {
	out, err := execOutput(c.ID, []string{"sh", "-c", `if [ -x "$1" ]; then echo yes; else echo no; fi`, "sh", path})
	switch strings.TrimSpace(out) {
	case "yes":
		return VenvUsable
	case "no":
		if err == nil {
			return VenvMissing
		}
	}
	return VenvUnknown
}

// WorkspaceVenvs reads (never modifies) the venvs directly under the workspace
// root of a uv = true container.
func WorkspaceVenvs(c Info) []VenvReport {
	root := c.Workspace()
	if root == "" {
		return nil
	}
	var probe func(string) string
	if c.Running() {
		probe = func(p string) string { return containerExecutable(c, p) }
	}
	return scanVenvs(root, homeEnv(c), UVPythonDir(c), probe)
}

func scanVenvs(root, home, pythonDir string, inContainer func(string) string) []VenvReport {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var out []VenvReport
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".venv") || len(out) >= maxVenvCount {
			continue
		}
		dir := filepath.Join(root, e.Name())
		cfg, ok := readPyvenvCfg(filepath.Join(dir, "pyvenv.cfg"))
		if !ok {
			continue
		}
		v := VenvReport{Name: e.Name(), Version: cfg["version_info"]}
		if v.Version == "" {
			v.Version = cfg["version"]
		}
		link := filepath.Join(dir, "bin", "python")
		if target, err := os.Readlink(link); err == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(link), target)
			}
			v.Interpreter = filepath.Clean(target)
		} else if h := cfg["home"]; h != "" {
			v.Interpreter = filepath.Join(h, "python")
		}
		// Standard-library venvs record the concrete base executable. A generic
		// python3 symlink can exist on both sides but select different minors.
		baseExecutable := cfg["executable"]
		if filepath.IsAbs(baseExecutable) {
			v.Interpreter = filepath.Clean(baseExecutable)
		}
		v.Location = venvLocation(v.Interpreter, root, home, pythonDir)
		v.Host = VenvMissing
		if fi, err := os.Stat(link); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			v.Host = VenvUsable
		}
		if filepath.IsAbs(baseExecutable) {
			if fi, err := os.Stat(baseExecutable); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
				v.Host = VenvMissing
			}
		}
		switch {
		case inContainer != nil:
			v.Container = inContainer(link)
		case v.Location == "host-python" || v.Location == "workspace":
			// Same path and content on both sides.
			v.Container = v.Host
		default:
			v.Container = VenvUnknown
		}
		out = append(out, v)
	}
	return out
}

func venvLocation(interpreter, root, home, pythonDir string) string {
	within := func(base string) bool {
		if base == "" || interpreter == "" {
			return false
		}
		rel, err := filepath.Rel(base, interpreter)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
	}
	switch {
	case within(pythonDir):
		return "host-python"
	case within(root):
		return "workspace"
	case within(home):
		return "home"
	}
	return "system"
}

// readPyvenvCfg bounds and never blocks on a container-written file.
func readPyvenvCfg(path string) (map[string]string, bool) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	cfg := map[string]string{}
	scan := bufio.NewScanner(io.LimitReader(f, 64<<10))
	for scan.Scan() {
		k, v, ok := strings.Cut(scan.Text(), "=")
		if ok {
			cfg[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return cfg, true
}
