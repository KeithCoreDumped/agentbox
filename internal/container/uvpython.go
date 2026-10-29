package container

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/linkagent"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
)

// hostUV is the host uv the tool layer resolves (PATH without the shim, symlinks
// resolved). Interpreter directories and installs always use this executable.
var hostUV = func() string {
	p := tools.HostCLI("uv")
	if p == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p
}

// resolveUVPython reads the host's current effective `uv python dir`.
var resolveUVPython = func() (string, error) { return uvcache.ResolvePythonDir(hostUV()) }

// prepareUVPython fixes the directory recorded for a new uv = true generation.
// It is resolved on every creation (first create, snapshot recreate, reset) and
// created as the host user when missing.
func prepareUVPython(o *createOpts) error {
	if !o.Grant.UV {
		o.UVPython = ""
		return nil
	}
	if o.UVPython == "" {
		dir, err := resolveUVPython()
		if err != nil {
			return fmt.Errorf("uv = true: %w", err)
		}
		o.UVPython = dir
	}
	var binds []string
	for _, m := range plannedMounts(o.Grant, o.Root, o.RunDir, o.Home) {
		if m.Type == "bind" {
			binds = append(binds, m.Destination)
		}
	}
	if o.Conda != nil {
		for _, m := range o.Conda.Mounts {
			binds = append(binds, m.Path)
		}
	}
	if err := uvcache.CheckPythonOverlap(o.UVPython, o.Home, binds); err != nil {
		return err
	}
	return uvcache.EnsurePythonDir(o.UVPython)
}

func hasUVPythonMount(mounts []homes.Mount, dir string) bool {
	for _, m := range mounts {
		if m.Type == "bind" && m.Source == dir && m.Target == dir && m.ReadOnly {
			return true
		}
	}
	return false
}

// validUVPythonCandidate requires the recorded directory and its read-only
// mount exactly when uv is granted; a revoked generation must not inherit them.
func validUVPythonCandidate(c Info, o *createOpts) error {
	recorded := c.Labels[uvcache.PythonLabel]
	if !o.Grant.UV {
		if recorded != "" {
			return fmt.Errorf("candidate has unexpected uv python label")
		}
		return nil
	}
	if o.UVPython == "" {
		o.UVPython = recorded
	}
	if recorded == "" || recorded != o.UVPython || uvcache.ValidPythonDir(recorded) != nil {
		return fmt.Errorf("candidate container %s does not record the host uv python dir", c.Name)
	}
	if !hasUVPythonMount(c.HostMounts, recorded) {
		return fmt.Errorf("candidate container %s missing readonly uv python mount %s", c.Name, recorded)
	}
	return nil
}

// recordedUVPythonMount is the label-recorded mount. Expected mounts use it,
// not the host's current value, so a changed `uv python dir` never triggers
// an implicit recreate; status and doctor suggest --rebuild instead.
func recordedUVPythonMount(c *Info) []LiveMount {
	if c == nil || c.Labels[uvcache.Label] != "true" || c.Labels[uvcache.PythonLabel] == "" {
		return nil
	}
	dir := c.Labels[uvcache.PythonLabel]
	return []LiveMount{{Type: "bind", Source: dir, Destination: dir, Mode: "ro"}}
}

// newUVPythonMount reports whether a uv = true recreate adds a host Python mount
// the old container lacks, so the shadow check must inspect that path.
func newUVPythonMount(c Info, g grants.Grant) bool {
	if !g.UV {
		return false
	}
	dir, err := resolveUVPython()
	return err != nil || !hasUVPythonMount(c.HostMounts, dir)
}

// checkUVPythonSource is the managed-call precondition: a missing bind source
// prevents Docker from starting the container.
func checkUVPythonSource(c Info) error {
	dir := c.Labels[uvcache.PythonLabel]
	if c.Labels[uvcache.Label] != "true" || dir == "" {
		return nil
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("host uv python dir %s recorded by this container is missing; restore the directory, or run `agentbox upgrade --rebuild` to record the current one", dir)
	}
	return nil
}

// UVPythonFindings compares the recorded host Python mount with the host's
// current `uv python dir`. Blocked findings are errors (the container cannot
// start); the others only suggest a rebuild.
func UVPythonFindings(c Info) []Finding {
	if c.Labels[uvcache.Label] != "true" {
		return nil
	}
	dir := c.Labels[uvcache.PythonLabel]
	if dir == "" {
		return []Finding{{Message: "uv: container does not share host uv-managed Python (created before this feature); run `agentbox upgrade --rebuild`"}}
	}
	var out []Finding
	if err := checkUVPythonSource(c); err != nil {
		out = append(out, Finding{Blocked: true, Message: "uv: " + err.Error()})
	} else if !hasUVPythonMount(c.HostMounts, dir) {
		out = append(out, Finding{Blocked: true, Message: fmt.Sprintf("uv: readonly host Python mount %s is absent; run `agentbox upgrade --rebuild`", dir)})
	}
	out = append(out, uvPythonEnvFinding(c, dir)...)
	current, err := resolveUVPython()
	switch {
	case err != nil:
		out = append(out, Finding{Message: fmt.Sprintf("uv: cannot compare with the host uv python dir: %v", err)})
	case current != dir:
		out = append(out, Finding{Message: fmt.Sprintf("uv: host uv python dir is now %s but this container mounts %s; run `agentbox upgrade --rebuild`", current, dir)})
	}
	return out
}

// pythonInstallConfig is registered with the link agent on every managed call:
// the recorded directory, the host's current one, the tool layer's host uv and
// the whitelisted host environment of this invocation. A problem only disables
// interpreter installs, never cache links.
func pythonInstallConfig(c Info, environ []string) linkagent.PythonConfig {
	p := linkagent.PythonConfig{Dir: UVPythonDir(c), Env: linkagent.PythonEnv(environ)}
	if p.Dir == "" {
		return p
	}
	if p.UV = hostUV(); p.UV == "" {
		p.Problem = "host uv not found"
		return p
	}
	dir, err := resolveUVPython()
	if err != nil {
		p.Problem = err.Error()
	}
	p.HostDir = dir
	return p
}

// UVPythonDir is the recorded host Python directory, or "".
func UVPythonDir(c Info) string {
	if c.Labels[uvcache.Label] != "true" {
		return ""
	}
	return c.Labels[uvcache.PythonLabel]
}

// uvPythonEnv points container uv at a recorded directory other than its
// default. uv has no configuration-file key for this directory, only the
// environment variable.
const uvPythonEnv = "UV_PYTHON_INSTALL_DIR"

// uvPythonInstallDir is the container's UV_PYTHON_INSTALL_DIR for a uv = true
// generation: the recorded directory when it differs from uv's default for the
// container HOME, otherwise "" (unset).
func uvPythonInstallDir(uv bool, dir, home string) string {
	if !uv || dir == "" || dir == uvcache.DefaultPythonDir(home) {
		return ""
	}
	return dir
}

// uvPythonEnvArgs sets UV_PYTHON_INSTALL_DIR for a non-default directory and
// otherwise clears any value a snapshot inherits (a bare --env, see runDocker).
func uvPythonEnvArgs(uv bool, dir, home string) []string {
	if v := uvPythonInstallDir(uv, dir, home); v != "" {
		return []string{"-e", uvPythonEnv + "=" + v}
	}
	return []string{"--env", uvPythonEnv}
}

// containerEnv returns the container's value of name and whether it is set.
func containerEnv(c Info, name string) (string, bool) {
	for _, e := range c.Env {
		if k, v, ok := strings.Cut(e, "="); ok && k == name {
			return v, true
		}
	}
	return "", false
}

// uvPythonEnvFinding reports a container whose UV_PYTHON_INSTALL_DIR does not
// match its recorded directory, for example one created before agentbox set
// it. Containers are not migrated; a rebuild sets the current value.
func uvPythonEnvFinding(c Info, dir string) []Finding {
	want := uvPythonInstallDir(true, dir, homeEnv(c))
	got, set := containerEnv(c, uvPythonEnv)
	switch {
	case want != "" && got != want:
		return []Finding{{Message: fmt.Sprintf("uv: host uv python dir %s is not uv's default but container %s is %q; container uv cannot find or install interpreters there; run `agentbox upgrade --rebuild`", dir, uvPythonEnv, got)}}
	case want == "" && set:
		return []Finding{{Message: fmt.Sprintf("uv: container %s=%s differs from the mounted default directory %s; run `agentbox upgrade --rebuild`", uvPythonEnv, got, dir)}}
	}
	return nil
}

// UVPythonNonDefault reports a recorded directory other than the one container
// uv uses by default; such containers set UV_PYTHON_INSTALL_DIR to it.
func UVPythonNonDefault(c Info) bool {
	dir := UVPythonDir(c)
	return uvPythonInstallDir(dir != "", dir, homeEnv(c)) != ""
}
