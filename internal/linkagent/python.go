package linkagent

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// MaxPythonVersions bounds one request; `uv python install` with no version
// would read the cwd's .python-version, and `upgrade` would act on all.
const MaxPythonVersions = 4

var pythonVersion = regexp.MustCompile(`^(cpython-)?3\.[0-9]{1,2}(\.[0-9]{1,3})?$|^cpython-3\.[0-9]{1,2}\.[0-9]{1,3}(\+[a-z]+)?-linux-[a-z0-9_]+-(gnu|musl)$`)

// ValidPythonVersion accepts 3.<minor>, 3.<minor>.<patch> (optionally with a
// cpython- prefix) and full uv keys such as cpython-3.12.13-linux-x86_64-gnu.
// Paths, URLs, options and other implementations are rejected.
func ValidPythonVersion(v string) bool { return pythonVersion.MatchString(v) }

// ValidatePythonRequest enforces the structured request (plan 261025 §4.7).
func ValidatePythonRequest(q PythonRequest) error {
	if q.Op != "install" && q.Op != "upgrade" {
		return fmt.Errorf("unsupported interpreter operation %q", q.Op)
	}
	if len(q.Versions) == 0 {
		return errors.New("name 1-4 Python versions explicitly, for example `uv python install 3.12`")
	}
	if len(q.Versions) > MaxPythonVersions {
		return fmt.Errorf("at most %d Python versions per request", MaxPythonVersions)
	}
	for _, v := range q.Versions {
		if !ValidPythonVersion(v) {
			return fmt.Errorf("unsupported Python version %q: use 3.<minor>, 3.<minor>.<patch>, cpython-3.<minor>[.<patch>] or a full uv key such as cpython-3.12.13-linux-x86_64-gnu", v)
		}
	}
	return nil
}

// PythonEnvKeys are the host variables an interpreter install may use: HOME
// and PATH of the registering CLI (the host uv configuration, executable
// directory and its PATH check follow them), proxy settings with the TLS trust
// settings they often need, the Python download mirror, and locations of the
// host uv configuration, cache and executable directory. The CLI passes their
// current values at each registration; the agent's own startup environment is
// not used. Values may hold credentials (proxy URLs): they are passed only to
// host uv and never logged.
var PythonEnvKeys = []string{
	"HOME", "PATH",
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "all_proxy", "no_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "UV_NATIVE_TLS",
	"UV_PYTHON_INSTALL_MIRROR",
	"UV_CONFIG_FILE",
	"XDG_CONFIG_HOME", "XDG_CONFIG_DIRS", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_BIN_HOME",
	"UV_CACHE_DIR", "UV_PYTHON_BIN_DIR",
}

// PythonEnv keeps whitelisted, non-empty entries of environ in a stable order.
func PythonEnv(environ []string) []string {
	allowed := map[string]bool{}
	for _, k := range PythonEnvKeys {
		allowed[k] = true
	}
	seen := map[string]string{}
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if ok && allowed[k] && v != "" && !strings.ContainsAny(v, "\x00\n") {
			seen[k] = v
		}
	}
	out := make([]string, 0, len(seen))
	for k, v := range seen {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// CheckPythonConfig is the admission check for one container's request.
func CheckPythonConfig(p PythonConfig) error {
	if p.Dir == "" {
		return errors.New("this container does not mount the host uv-managed Python directory; run `agentbox upgrade --rebuild`")
	}
	if p.Problem != "" {
		return errors.New(p.Problem)
	}
	if p.HostDir != p.Dir {
		return fmt.Errorf("host uv python dir is now %s but this container mounts %s; run `agentbox upgrade --rebuild`", p.HostDir, p.Dir)
	}
	if !filepath.IsAbs(p.UV) {
		return errors.New("host uv is unavailable")
	}
	if fi, err := os.Stat(p.Dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("host uv python dir %s is missing; run `agentbox upgrade --rebuild`", p.Dir)
	}
	return nil
}

// installEnv is built from scratch: no container value and no variable the
// agent inherited when it started, except HOME as a fallback when the
// registration has none. PATH falls back to a fixed system path.
func installEnv(p PythonConfig) []string {
	env := PythonEnv(p.Env)
	var home, path bool
	for _, kv := range env {
		home = home || strings.HasPrefix(kv, "HOME=")
		path = path || strings.HasPrefix(kv, "PATH=")
	}
	if !path {
		env = append(env, "PATH=/usr/local/bin:/usr/bin:/bin")
	}
	if !home {
		if h := agentHome(); h != "" {
			env = append(env, "HOME="+h)
		}
	}
	return append(env, "UV_PYTHON_INSTALL_DIR="+p.Dir)
}

// agentHome is the agent user's home: $HOME, else the passwd entry.
func agentHome() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	if u, err := user.Current(); err == nil {
		return u.HomeDir
	}
	return ""
}
