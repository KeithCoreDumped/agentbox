package pkgcfg

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/mountspec"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

const CondaLabel = "agentbox.conda"

type MountIdentity struct {
	Path       string
	Dev, Inode uint64
}
type CondaInfo struct {
	Prefix   string
	PkgsDirs []string
	Mounts   []MountIdentity
}

func condaPrefix(exe string) string {
	real, e := filepath.EvalSymlinks(exe)
	if e != nil {
		return ""
	}
	parent := filepath.Dir(real)
	if filepath.Base(parent) != "bin" && filepath.Base(parent) != "condabin" {
		return ""
	}
	p := filepath.Dir(parent)
	if _, e = os.Stat(filepath.Join(p, "condabin", "conda")); e != nil {
		return ""
	}
	return p
}

// FindCondaPrefix does not execute conda and is suitable for grant validation.
// A recorded prefix is authoritative: its disappearance must not silently
// select a different installation with a different mount set.
func FindCondaPrefix(recorded string) (string, error) {
	if recorded != "" {
		p := filepath.Clean(recorded)
		if canonical := condaPrefix(filepath.Join(p, "condabin", "conda")); canonical != "" {
			if canonical != p {
				return "", fmt.Errorf("host conda prefix %s resolves to %s; run `agentbox grant apply` to record the canonical prefix", p, canonical)
			}
			return p, nil
		}
		return "", fmt.Errorf("host conda %s recorded by this container was not found; restore it, or run `agentbox grant apply` to record the current host conda", p)
	}
	var candidates []string
	if p := os.Getenv("CONDA_EXE"); p != "" {
		candidates = append(candidates, p)
	}
	if p, e := exec.LookPath("conda"); e == nil {
		candidates = append(candidates, p)
	}
	home, _ := os.UserHomeDir()
	for _, n := range []string{"miniforge3", "miniconda3", "anaconda3", "mambaforge"} {
		candidates = append(candidates, filepath.Join(home, n, "condabin", "conda"))
	}
	for _, p := range candidates {
		if prefix := condaPrefix(p); prefix != "" {
			return prefix, nil
		}
	}
	return "", fmt.Errorf("conda = true requires a host conda installation (CONDA_EXE, PATH, or a standard HOME prefix)")
}

// safeCondaMount rejects paths that are unsafe to bind read-only at the same
// path. Overlap with other agentbox mounts is checked by CheckOverlap.
func safeCondaMount(path, home string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, ",\n\r:") {
		return fmt.Errorf("unsafe conda mount path %q", path)
	}
	for _, p := range []string{"/", "/usr", "/usr/local", "/opt", "/home", home} {
		if path == p {
			return fmt.Errorf("unsafe conda mount path %q: it would replace %s in the container", path, p)
		}
	}
	for _, p := range []string{"/etc", "/proc", "/sys", "/dev", "/run", "/var/run", "/boot"} {
		if path == p || strings.HasPrefix(path, p+"/") {
			return fmt.Errorf("unsafe conda mount path %q", path)
		}
	}
	for _, n := range []string{".ssh", ".claude", ".codex", ".grok", ".config", ".aws", ".gnupg", ".docker", ".kube"} {
		p := filepath.Join(home, n)
		if path == p || strings.HasPrefix(path, p+"/") {
			return fmt.Errorf("unsafe conda mount path %q", path)
		}
	}
	return nil
}

func overlaps(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") || a == "/" || b == "/"
}

// CheckOverlap rejects conda mounts equal to, above or below another
// agentbox mount destination (tool root, RunDir, workspace, grant mounts).
func (c *CondaInfo) CheckOverlap(reserved []string) error {
	for _, m := range c.Mounts {
		for _, r := range reserved {
			if overlaps(m.Path, filepath.Clean(r)) {
				return fmt.Errorf("conda mount %s overlaps agentbox mount %s; move the conda installation or package cache", m.Path, r)
			}
		}
	}
	return nil
}
func identity(path string) (MountIdentity, error) {
	fi, e := os.Stat(path)
	if e != nil {
		return MountIdentity{}, e
	}
	if !fi.IsDir() {
		return MountIdentity{}, fmt.Errorf("conda mount %s is not a directory", path)
	}
	v := reflect.Indirect(reflect.ValueOf(fi.Sys()))
	var dev, ino uint64
	if v.IsValid() && v.Kind() == reflect.Struct {
		if f := v.FieldByName("Dev"); f.IsValid() {
			dev = f.Convert(reflect.TypeOf(uint64(0))).Uint()
		}
		if f := v.FieldByName("Ino"); f.IsValid() {
			ino = f.Uint()
		}
	}
	return MountIdentity{path, dev, ino}, nil
}

func DetectConda(recordedPrefix string) (*CondaInfo, error) {
	prefix, e := FindCondaPrefix(recordedPrefix)
	if e != nil {
		return nil, e
	}
	home, _ := os.UserHomeDir()
	if e = safeCondaMount(prefix, home); e != nil {
		return nil, e
	}
	exe := filepath.Join(prefix, "condabin", "conda")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	b, e := exec.CommandContext(ctx, exe, "config", "--show", "pkgs_dirs", "--json").Output()
	if e != nil {
		return nil, fmt.Errorf("read host conda pkgs_dirs: %w", e)
	}
	var result struct {
		Dirs []string `json:"pkgs_dirs"`
	}
	if json.Unmarshal(b, &result) != nil {
		return nil, fmt.Errorf("host conda returned invalid pkgs_dirs JSON")
	}
	info := &CondaInfo{Prefix: prefix}
	seen := map[string]bool{}
	for _, p := range append([]string{prefix}, result.Dirs...) {
		if strings.HasPrefix(p, "~/") {
			p = filepath.Join(home, p[2:])
		}
		real, e := filepath.EvalSymlinks(p)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return nil, e
		}
		p = real
		if e = safeCondaMount(p, home); e != nil {
			return nil, e
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		m, e := identity(p)
		if e != nil {
			return nil, e
		}
		info.Mounts = append(info.Mounts, m)
		if p != prefix {
			info.PkgsDirs = append(info.PkgsDirs, p)
		}
	}
	return info, nil
}
func (c *CondaInfo) Check() error  { _, e := FindCondaPrefix(c.Prefix); return e }
func (c *CondaInfo) Label() string { b, _ := json.Marshal(c); return string(b) }
func ParseCondaLabel(raw string) (*CondaInfo, error) {
	var c CondaInfo
	if e := json.Unmarshal([]byte(raw), &c); e != nil {
		return nil, fmt.Errorf("invalid conda container label")
	}
	if c.Prefix == "" {
		return nil, fmt.Errorf("conda container label has no prefix")
	}
	return &c, nil
}
func (c *CondaInfo) DockerArgs() []string {
	var args []string
	for _, m := range c.Mounts {
		args = append(args, "--mount", mountspec.Bind(m.Path, m.Path, true))
	}
	return append(args, "--env", "CONDARC="+paths.GuestConfigDir+"/condarc", "--label", CondaLabel+"="+c.Label())
}

// CompareConda reports recorded mounts whose host directory was removed or
// replaced (for example a reinstall in place). Bind mounts keep the old
// directory, so the container must be rebuilt. Package caches added to the
// host configuration later are not mounted and are not reported.
func CompareConda(recorded *CondaInfo) ([]string, error) {
	if _, e := FindCondaPrefix(recorded.Prefix); e != nil {
		return nil, e
	}
	var changed []string
	for _, m := range recorded.Mounts {
		live, e := identity(m.Path)
		if e != nil {
			changed = append(changed, "conda mount missing: "+m.Path+"; run `agentbox grant apply`")
		} else if live != m {
			changed = append(changed, "conda mount changed: "+m.Path+"; run `agentbox grant apply`")
		}
	}
	return changed, nil
}

// condaHostKeys depend on the host network; agentbox does not forward proxies.
var condaHostKeys = map[string]bool{"proxy_servers": true}

// condarc renders the container .condarc from the host ~/.condarc. Host proxy
// settings, CA bundle paths and local channels are omitted: they name host
// resources that do not exist inside the container. Credential-bearing channel
// URLs are omitted like uv/pip index URLs, so no secret reaches the container.
func condarc(home string, c *CondaInfo, r *Report, readers ...*hostinput.Reader) ([]byte, error) {
	var m map[string]any
	p := filepath.Join(home, ".condarc")
	b, e := hostinput.ReadFile(hostinput.First(readers), p, hostinput.MaxConfigSize)
	if e != nil && !os.IsNotExist(e) {
		return nil, fmt.Errorf("read conda config %s: %w", p, e)
	}
	if len(b) > 0 {
		if e = yaml.Unmarshal(b, &m); e != nil {
			return nil, fmt.Errorf("invalid conda config %s", p)
		}
	}
	// An empty document ("---" or "null") leaves m nil.
	if m == nil {
		m = map[string]any{}
	}
	for k := range condaHostKeys {
		if _, ok := m[k]; ok {
			delete(m, k)
			r.Omitted = append(r.Omitted, "condarc "+k)
		}
	}
	if v, ok := m["ssl_verify"].(string); ok && localPath(v) {
		delete(m, "ssl_verify")
		r.Omitted = append(r.Omitted, "condarc ssl_verify (local path)")
	}
	if v, ok := m["channel_alias"].(string); ok && unsafeURL(v) {
		delete(m, "channel_alias")
		r.Omitted = append(r.Omitted, "condarc channel_alias (credentials)")
	}
	for _, k := range []string{"channels", "default_channels"} {
		if list, ok := m[k].([]any); ok {
			keep := []any{}
			for _, v := range list {
				if s, ok := v.(string); ok {
					if why := channelHostOnly(s); why != "" {
						r.Omitted = append(r.Omitted, "condarc "+k+" ("+why+")")
						continue
					}
				}
				keep = append(keep, v)
			}
			m[k] = keep
		}
	}
	if custom, ok := m["custom_channels"].(map[string]any); ok {
		for name, v := range custom {
			if s, ok := v.(string); ok {
				if why := channelHostOnly(s); why != "" {
					delete(custom, name)
					r.Omitted = append(r.Omitted, "condarc custom_channels."+name+" ("+why+")")
				}
			}
		}
	}
	return condarcYAML(home, c, m)
}

// channelHostOnly names why a channel must not reach the container, or "".
func channelHostOnly(s string) string {
	if localPath(s) {
		return "local path"
	}
	if unsafeURL(s) {
		return "credentials"
	}
	return ""
}

// condarcYAML adds the agentbox-owned cache and environment directories.
func condarcYAML(home string, c *CondaInfo, m map[string]any) ([]byte, error) {
	m["pkgs_dirs"] = append([]string{filepath.Join(home, ".cache", "agentbox", "conda-pkgs")}, c.PkgsDirs...)
	m["envs_dirs"] = []string{filepath.Join(home, ".conda", "envs")}
	return yaml.Marshal(m)
}
