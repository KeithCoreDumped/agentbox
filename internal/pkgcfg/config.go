// Package pkgcfg generates container-local package manager configuration.
package pkgcfg

import (
	"bufio"
	"bytes"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode"

	"crypto/rand"
	"encoding/hex"
	"github.com/BurntSushi/toml"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
)

type Options struct {
	Input      *hostinput.Reader
	Home, GOOS string
	UVCacheDir string
	UVLinkMode string
	Conda      *CondaInfo
}

// Report lists sources and omitted keys, never values. Errors names host
// sources that could not be read or parsed; Refresh keeps the previously
// generated file (or writes agentbox-only settings on first run) for those and
// also reports them as Warnings.
type Report struct {
	UVSources, PipSources, Warnings, Omitted, Errors []string
	UVLinkModeOverridden                             bool
	Conda                                            *CondaInfo
}

func configHome(home string) string {
	if p := os.Getenv("XDG_CONFIG_HOME"); p != "" {
		return p
	}
	return filepath.Join(home, ".config")
}
func configDirs() []string {
	if p := os.Getenv("XDG_CONFIG_DIRS"); p != "" {
		return filepath.SplitList(p)
	}
	return []string{"/etc/xdg"}
}

// UVSources returns the first existing system file followed by the user file.
// uv uses only the first system configuration; XDG takes priority over /etc.
func UVSources(home string, readers ...*hostinput.Reader) []string {
	var out []string
	candidates := []string{}
	for _, d := range configDirs() {
		candidates = append(candidates, filepath.Join(d, "uv", "uv.toml"))
	}
	candidates = append(candidates, "/etc/uv/uv.toml")
	for _, p := range candidates {
		if err := hostinput.First(readers).Check(p, hostinput.MaxConfigSize); !os.IsNotExist(err) {
			out = append(out, p)
			break
		}
	}
	return append(out, filepath.Join(configHome(home), "uv", "uv.toml"))
}

func array(v any) ([]any, bool) {
	switch a := v.(type) {
	case []any:
		return a, true
	case []map[string]any:
		out := make([]any, len(a))
		for i := range a {
			out[i] = a[i]
		}
		return out, true
	}
	return nil, false
}

// MergeUV recursively merges tables; higher-priority arrays are prepended.
func MergeUV(low, high map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range low {
		out[k] = v
	}
	for k, v := range high {
		if h, ok := v.(map[string]any); ok {
			if l, ok := out[k].(map[string]any); ok {
				v = MergeUV(l, h)
			}
		} else if h, ok := array(v); ok {
			if l, ok := array(out[k]); ok {
				v = append(append([]any{}, h...), l...)
			}
		}
		out[k] = v
	}
	return out
}

// HostUV reads the merged host settings before host-only keys are filtered.
func HostUV(home string, readers ...*hostinput.Reader) (map[string]any, error) {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	m, _, err := loadUV(UVSources(home, readers...), readers...)
	return m, err
}

func loadUV(paths []string, readers ...*hostinput.Reader) (map[string]any, []string, error) {
	out := map[string]any{}
	var used []string
	for _, p := range paths {
		b, e := hostinput.ReadFile(hostinput.First(readers), p, hostinput.MaxConfigSize)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return nil, used, fmt.Errorf("read uv config %s: %w", p, e)
		}
		var m map[string]any
		if _, e = toml.Decode(string(b), &m); e != nil {
			return nil, used, fmt.Errorf("invalid uv config %s", p)
		}
		out = MergeUV(out, m)
		used = append(used, p)
	}
	return out, used, nil
}

// unsafeURL deliberately treats malformed URLs and common credential query/path
// forms as secret too. Warnings name keys, never their values.
func unsafeURL(s string) bool {
	for _, part := range strings.Fields(s) {
		if !strings.Contains(part, "://") {
			continue
		}
		u, e := url.Parse(part)
		if e != nil {
			return true
		}
		if u.User != nil {
			return true
		}
		for k := range u.Query() {
			if secretName(k) {
				return true
			}
		}
		if strings.Contains(u.Path, "/t/") {
			return true
		}
	}
	return false
}

// secretName matches whole words of a query parameter name, so keyword=
// or monkey= are not treated as credentials while api_key= and authToken= are.
func secretName(k string) bool {
	words := strings.FieldsFunc(strings.ToLower(k), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for _, w := range words {
		switch w {
		case "key", "apikey", "accesskey", "passwd", "auth":
			return true
		}
		for _, s := range []string{"token", "password", "secret"} {
			if strings.HasSuffix(w, s) {
				return true
			}
		}
	}
	return false
}

// localPath reports host filesystem references that do not exist at the same
// meaning inside the container: file:// URLs and absolute, home or relative paths.
func localPath(s string) bool {
	if strings.HasPrefix(strings.ToLower(s), "file:") {
		return true
	}
	return !strings.Contains(s, "://") && (strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~") || strings.HasPrefix(s, "."))
}

// hostDirKeys name host directories; the container uses its own defaults.
var hostDirKeys = map[string]bool{"cache-dir": true, "python-install-dir": true, "tool-dir": true, "tool-bin-dir": true}

func filterUV(m map[string]any, prefix string, r *Report) {
	for k, v := range m {
		key := prefix + k
		if hostDirKeys[k] || k == "username" || k == "password" || strings.Contains(k, "token") || strings.Contains(k, "secret") {
			delete(m, k)
			r.Omitted = append(r.Omitted, key)
			continue
		}
		if a, ok := array(v); ok {
			v = a
		}
		switch x := v.(type) {
		case string:
			if unsafeURL(x) {
				delete(m, k)
				r.Warnings = append(r.Warnings, "omitted credential-bearing uv "+key)
			} else if k == "find-links" && localPath(x) {
				delete(m, k)
				r.Omitted = append(r.Omitted, key+" (local path)")
			}
		case map[string]any:
			filterUV(x, key+".", r)
		case []any:
			var keep []any
			for _, a := range x {
				switch z := a.(type) {
				case string:
					if unsafeURL(z) {
						r.Warnings = append(r.Warnings, "omitted credential-bearing uv "+key)
						continue
					}
					if k == "find-links" && localPath(z) {
						r.Omitted = append(r.Omitted, key+" (local path)")
						continue
					}
				case map[string]any:
					if u, ok := z["url"].(string); ok && unsafeURL(u) {
						r.Warnings = append(r.Warnings, "omitted credential-bearing uv "+key)
						continue
					}
					filterUV(z, key+".", r)
				}
				keep = append(keep, a)
			}
			m[k] = keep
		}
	}
}

func PipSources(home string, readers ...*hostinput.Reader) []string {
	if os.Getenv("PIP_CONFIG_FILE") == os.DevNull {
		return nil
	}
	var out []string
	for _, d := range configDirs() {
		out = append(out, filepath.Join(d, "pip", "pip.conf"))
	}
	out = append(out, "/etc/pip.conf")
	custom := os.Getenv("PIP_CONFIG_FILE")
	if custom == "" || hostinput.First(readers).Check(custom, hostinput.MaxConfigSize) != nil {
		out = append(out, filepath.Join(home, ".pip", "pip.conf"), filepath.Join(configHome(home), "pip", "pip.conf"))
	}
	if custom != "" {
		out = append(out, custom)
	}
	return out
}

func parseINI(b []byte) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	section, key := "", ""
	scan := bufio.NewScanner(bytes.NewReader(b))
	scan.Buffer(make([]byte, 4096), 4<<20)
	for scan.Scan() {
		raw := scan.Text()
		s := strings.TrimSpace(raw)
		if s == "" || strings.HasPrefix(s, "#") || strings.HasPrefix(s, ";") {
			continue
		}
		if (raw[0] == ' ' || raw[0] == '\t') && key != "" {
			out[section][key] += "\n" + s
			continue
		}
		if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
			// Like configparser, section names are case-sensitive.
			section = strings.TrimSpace(s[1 : len(s)-1])
			if out[section] == nil {
				out[section] = map[string]string{}
			}
			key = ""
			continue
		}
		i := strings.IndexAny(s, "=:")
		if i < 0 || section == "" {
			return nil, fmt.Errorf("invalid pip INI configuration")
		}
		key = strings.TrimPrefix(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s[:i])), "_", "-"), "--")
		out[section][key] = strings.TrimSpace(s[i+1:])
	}
	return out, scan.Err()
}
func generatePip(paths []string, r *Report, readers ...*hostinput.Reader) ([]byte, error) {
	merged := map[string]map[string]string{}
	for _, p := range paths {
		b, e := hostinput.ReadFile(hostinput.First(readers), p, hostinput.MaxConfigSize)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return nil, fmt.Errorf("read pip config %s: %w", p, e)
		}
		m, e := parseINI(b)
		if e != nil {
			return nil, fmt.Errorf("invalid pip config %s", p)
		}
		r.PipSources = append(r.PipSources, p)
		for section, kv := range m {
			if merged[section] == nil {
				merged[section] = map[string]string{}
			}
			for k, v := range kv {
				merged[section][k] = v
			}
		}
	}
	allowed := map[string]bool{"index-url": true, "extra-index-url": true, "trusted-host": true, "find-links": true, "timeout": true, "retries": true}
	var out strings.Builder
	for _, section := range sortedKeys(merged) {
		var body strings.Builder
		for _, k := range sortedKeys(merged[section]) {
			v := merged[section][k]
			if !allowed[k] {
				r.Omitted = append(r.Omitted, "pip "+section+"."+k)
				continue
			}
			if unsafeURL(v) {
				r.Warnings = append(r.Warnings, "omitted credential-bearing pip "+section+"."+k)
				continue
			}
			if k == "find-links" {
				var keep []string
				for _, f := range strings.Fields(v) {
					if localPath(f) {
						r.Omitted = append(r.Omitted, "pip "+section+"."+k+" (local path)")
						continue
					}
					keep = append(keep, f)
				}
				if len(keep) == 0 {
					continue
				}
				v = strings.Join(keep, "\n")
			}
			body.WriteString(k + " = " + strings.ReplaceAll(v, "\n", "\n    ") + "\n")
		}
		if body.Len() > 0 {
			out.WriteString("[" + section + "]\n" + body.String() + "\n")
		}
	}
	return []byte(out.String()), nil
}
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Inspect reports source paths, omitted keys and unreadable sources without
// writing generated files or exposing configuration values. Doctor can call
// this outside a session.
func Inspect(opts Options) Report {
	var r Report
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.GOOS != "linux" {
		return r
	}
	if opts.Home == "" {
		opts.Home, _ = os.UserHomeDir()
	}
	uv, used, e := loadUV(UVSources(opts.Home, opts.Input), opts.Input)
	r.UVSources = used
	if e != nil {
		r.Errors = append(r.Errors, e.Error())
	} else {
		filterUV(uv, "", &r)
		if opts.UVLinkMode != "" {
			if v, ok := uv["link-mode"]; ok && v != opts.UVLinkMode {
				r.UVLinkModeOverridden = true
			}
			uv["link-mode"] = opts.UVLinkMode
		}
	}
	if _, e = generatePip(PipSources(opts.Home, opts.Input), &r, opts.Input); e != nil {
		r.Errors = append(r.Errors, e.Error())
	}
	if opts.Conda != nil {
		if _, e = condarc(opts.Home, opts.Conda, &r, opts.Input); e != nil {
			r.Errors = append(r.Errors, e.Error())
		}
		r.Conda = opts.Conda
	}
	return r
}

// sourceError records a host source that could not be used. The previously
// generated file stays in place so one bad edit does not block every session;
// without one, fallback (agentbox-owned settings only) is written instead.
func (r *Report) sourceError(root *os.Root, e error, path string, fallback []byte) error {
	r.Errors = append(r.Errors, e.Error())
	name := filepath.Base(path)
	if _, le := root.Lstat(path); !os.IsNotExist(le) {
		r.Warnings = append(r.Warnings, e.Error()+"; keeping the previously generated "+name)
		return nil
	}
	r.Warnings = append(r.Warnings, e.Error()+"; no previously generated "+name+", host settings ignored")
	return writeChanged(root, path, fallback)
}

func writeChanged(root *os.Root, path string, b []byte) error {
	old, e := readGenerated(root, path)
	if e == nil && bytes.Equal(old, b) {
		return nil
	}
	if e = root.MkdirAll(filepath.Dir(path), 0o700); e != nil {
		return e
	}
	nonce := make([]byte, 16)
	if _, e = rand.Read(nonce); e != nil {
		return e
	}
	tmp := filepath.Join(filepath.Dir(path), ".pkgcfg-"+hex.EncodeToString(nonce))
	f, e := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if e != nil {
		return e
	}
	defer root.Remove(tmp)
	if _, e = f.Write(b); e != nil {
		f.Close()
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	return root.Rename(tmp, path)
}

// Refresh regenerates RunDir/config. Unreadable or invalid host sources are
// warnings, not errors; a missing recorded conda prefix is still an error.
func Refresh(runDir string, opts Options) (Report, error) {
	var r Report
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.Home == "" {
		opts.Home, _ = os.UserHomeDir()
	}
	if e := os.MkdirAll(runDir, 0o700); e != nil {
		return r, e
	}
	root, e := os.OpenRoot(runDir)
	if e != nil {
		return r, e
	}
	defer root.Close()
	dir := "config"
	condaLink := filepath.Join("tools", "bin", "conda")
	if opts.GOOS != "linux" {
		for _, p := range []string{filepath.Join(dir, "uv.toml"), filepath.Join(dir, "pip.conf"), filepath.Join(dir, "condarc"), condaLink} {
			if e := root.Remove(p); e != nil && !os.IsNotExist(e) {
				return r, e
			}
		}
		return r, nil
	}
	uv, used, e := loadUV(UVSources(opts.Home, opts.Input), opts.Input)
	r.UVSources = used
	if e != nil {
		var own bytes.Buffer
		settings := map[string]any{}
		if opts.UVCacheDir != "" {
			settings["cache-dir"] = opts.UVCacheDir
		}
		if opts.UVLinkMode != "" {
			settings["link-mode"] = opts.UVLinkMode
		}
		if err := toml.NewEncoder(&own).Encode(settings); err != nil {
			return r, err
		}
		if e = r.sourceError(root, e, filepath.Join(dir, "uv.toml"), own.Bytes()); e != nil {
			return r, e
		}
	} else {
		filterUV(uv, "", &r)
		if opts.UVLinkMode != "" {
			if v, ok := uv["link-mode"]; ok && v != opts.UVLinkMode {
				r.UVLinkModeOverridden = true
			}
			uv["link-mode"] = opts.UVLinkMode
		}
		if opts.UVCacheDir != "" {
			uv["cache-dir"] = opts.UVCacheDir
		}
		var b bytes.Buffer
		if e = toml.NewEncoder(&b).Encode(uv); e != nil {
			return r, e
		}
		if e = writeChanged(root, filepath.Join(dir, "uv.toml"), b.Bytes()); e != nil {
			return r, e
		}
	}
	// Even a retained file must obey this container's recorded cache grant.
	// Rebuilds can reuse a RunDir whose previous generation had another grant.
	if e := enforceUVCache(root, filepath.Join(dir, "uv.toml"), opts.UVCacheDir, opts.UVLinkMode, &r); e != nil {
		return r, e
	}
	if pip, e := generatePip(PipSources(opts.Home, opts.Input), &r, opts.Input); e != nil {
		if e = r.sourceError(root, e, filepath.Join(dir, "pip.conf"), nil); e != nil {
			return r, e
		}
	} else if e = writeChanged(root, filepath.Join(dir, "pip.conf"), pip); e != nil {
		return r, e
	}
	if opts.Conda == nil {
		for _, p := range []string{filepath.Join(dir, "condarc"), condaLink} {
			if e = root.Remove(p); e != nil && !os.IsNotExist(e) {
				return r, e
			}
		}
		return r, nil
	}
	if e = opts.Conda.Check(); e != nil {
		return r, e
	}
	if b, e := condarc(opts.Home, opts.Conda, &r, opts.Input); e != nil {
		own, ye := condarcYAML(opts.Home, opts.Conda, map[string]any{})
		if ye != nil {
			return r, ye
		}
		if e = r.sourceError(root, e, filepath.Join(dir, "condarc"), own); e != nil {
			return r, e
		}
	} else if e = writeChanged(root, filepath.Join(dir, "condarc"), b); e != nil {
		return r, e
	}
	if e = root.MkdirAll(filepath.Dir(condaLink), 0o700); e != nil {
		return r, e
	}
	if e = replaceSymlink(root, filepath.Join(opts.Conda.Prefix, "condabin", "conda"), condaLink); e != nil {
		return r, e
	}
	r.Conda = opts.Conda
	return r, nil
}

// replaceSymlink renames a fresh link over path so the container never sees
// the command missing during a refresh.
func replaceSymlink(root *os.Root, target, path string) error {
	if old, e := root.Readlink(path); e == nil && old == target {
		return nil
	}
	nonce := make([]byte, 16)
	if _, e := rand.Read(nonce); e != nil {
		return e
	}
	tmp := filepath.Join(filepath.Dir(path), ".pkgcfg-"+hex.EncodeToString(nonce))
	if e := root.Symlink(target, tmp); e != nil {
		return e
	}
	if e := root.Rename(tmp, path); e != nil {
		_ = root.Remove(tmp)
		return e
	}
	return nil
}

func enforceUVCache(root *os.Root, path, cache, mode string, report *Report) error {
	b, err := readGenerated(root, path)
	if err != nil {
		return err
	}
	m := map[string]any{}
	if _, err = toml.Decode(string(b), &m); err != nil {
		// Generated files are container-writable; only retain parseable settings.
		m = map[string]any{}
	}
	if mode != "" {
		if v, ok := m["link-mode"]; ok && v != mode {
			report.UVLinkModeOverridden = true
		}
		m["link-mode"] = mode
	}
	delete(m, "cache-dir")
	if cache != "" {
		m["cache-dir"] = cache
	}
	var out bytes.Buffer
	if err = toml.NewEncoder(&out).Encode(m); err != nil {
		return err
	}
	return writeChanged(root, path, out.Bytes())
}
