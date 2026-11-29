// Package tools maintains the host-owned, read-only tool tree shared by containers.
package tools

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/KeithCoreDumped/agentbox/internal/version"
)

const GuestRoot = "/opt/agentbox/tools"

// GuestBin is the container PATH entry of the tool layer (layout 2).
const GuestBin = paths.GuestToolsBin

var Names = []string{"claude", "codex", "grok", "agy", "ccstatusline", "uv", "gh"}

type Source struct {
	Name        string            `json:"name"`
	Version     string            `json:"version"`
	Root        string            `json:"root"`
	Executables map[string]string `json:"executables"`
	Identity    string            `json:"identity"`
	Reason      string            `json:"reason,omitempty"`
}
type Entry struct {
	Source
	Directory string `json:"directory"`
	Method    string `json:"method"`
	Warning   string `json:"warning,omitempty"`
	// Problem classifies the last refresh for doctor: ProblemHostMissing,
	// ProblemUnavailable or ProblemFallback. Network marks a download
	// failure that proxy or mirror configuration may fix.
	Problem string `json:"problem,omitempty"`
	Network bool   `json:"network,omitempty"`
}

const (
	// ProblemHostMissing: the host has no such tool; it is optional and
	// absent in containers. Nothing is downloaded.
	ProblemHostMissing = "host-missing"
	// ProblemUnavailable: the host tool is unusable or preparing it failed
	// with no published version to fall back to.
	ProblemUnavailable = "unavailable"
	// ProblemFallback: preparing failed; the published version is used.
	ProblemFallback = "fallback"
)

// HostMissingReason is the Reason of a ProblemHostMissing entry.
const HostMissingReason = "host tool not found"

type Options struct {
	UVLinks  bool
	Resolve  func(string) string
	Arch     string
	GOOS     string
	Mirrors  map[string]string
	Manifest *release.Manifest
	// Progress receives download status lines (stderr); nil discards them.
	Progress io.Writer
	// Context cancels downloads and lock waits in addition to Ctrl-C.
	Context context.Context
	// Offline uses only versions already published: it never downloads and
	// never waits for a tool lock another process holds. Starts under the
	// workspace provisioning lock use it; the download happens beforehand.
	Offline bool
}

func EnsureRoots() error {
	for _, p := range []string{paths.ToolsDir(), paths.EmptyDir()} {
		if err := os.MkdirAll(p, 0755); err != nil {
			return err
		}
	}
	return nil
}

// Resolve recognizes native and npm installations, never executing a shim.
func Resolve(name, entry, arch string) (Source, error) {
	s := Source{Name: name, Executables: map[string]string{name: name}}
	if entry == "" {
		s.Reason = HostMissingReason
		return s, nil
	}
	real, err := filepath.EvalSymlinks(entry)
	if err != nil {
		return s, err
	}
	s.Root = real
	if name == "grok" && CheckELF(real, arch) != nil {
		home, _ := os.UserHomeDir()
		a := "x86_64"
		na := "x64"
		if arch == "arm64" {
			a = "aarch64"
			na = "arm64"
		}
		candidates := []string{filepath.Join(home, ".grok", "downloads", "grok-linux-"+a), filepath.Join(home, ".grok", "downloads", "grok-linux-"+na)}
		if gh := os.Getenv("GROK_HOME"); gh != "" {
			candidates = append([]string{filepath.Join(gh, "downloads", "grok-linux-"+a)}, candidates...)
		}
		for parent := filepath.Dir(real); parent != filepath.Dir(parent); parent = filepath.Dir(parent) {
			candidates = append(candidates, filepath.Join(parent, "node_modules", "@xai-official", "grok-linux-"+na, "bin", "grok"))
			if filepath.Base(parent) == "@xai-official" {
				candidates = append(candidates, filepath.Join(parent, "grok-linux-"+na, "bin", "grok"))
			}
		}
		for _, candidate := range candidates {
			if CheckELF(candidate, arch) == nil {
				s.Root = candidate
				break
			}
		}
	}
	if name == "claude" && CheckELF(real, arch) != nil {
		pkg := filepath.Dir(real)
		for _, candidate := range []string{filepath.Join(pkg, "bin", "claude.exe"), filepath.Join(pkg, "claude.exe")} {
			if CheckELF(candidate, arch) == nil {
				s.Root = candidate
				break
			}
		}
	}
	if name == "ccstatusline" {
		root := filepath.Dir(filepath.Dir(real))
		if filepath.Base(real) != "ccstatusline.js" {
			s.Reason = "unrecognized ccstatusline entry"
			return s, nil
		}
		s.Root = root
		s.Executables[name] = "dist/ccstatusline.js"
		// Only bundled releases are supported: the single dist file runs with
		// the image Node, so the host package is platform independent.
		raw, err := os.ReadFile(filepath.Join(root, "package.json"))
		if err != nil {
			return s, err
		}
		var pkg struct {
			Version      string
			Dependencies map[string]string
		}
		if err = json.Unmarshal(raw, &pkg); err != nil {
			return s, err
		}
		if len(pkg.Dependencies) > 0 {
			s.Reason = "upgrade host ccstatusline"
			return s, nil
		}
		if s.Version = pkg.Version; !safeVersion(s.Version) {
			return s, errors.New("cannot parse ccstatusline version")
		}
	} else if name == "codex" {
		triple := "x86_64-unknown-linux-musl"
		npmarch := "x64"
		if arch == "arm64" {
			triple = "aarch64-unknown-linux-musl"
			npmarch = "arm64"
		}
		if filepath.Base(real) == "codex.js" {
			pkgroot := filepath.Dir(filepath.Dir(real))
			candidates := []string{filepath.Join(pkgroot, "node_modules", "@openai", "codex-linux-"+npmarch, "vendor", triple), filepath.Join(filepath.Dir(pkgroot), "codex-linux-"+npmarch, "vendor", triple), filepath.Join(pkgroot, "vendor", triple)}
			for _, root := range candidates {
				if _, e := os.Stat(filepath.Join(root, "bin", "codex")); e == nil {
					s.Root = root
					s.Executables[name] = "bin/codex"
					break
				}
			}
		} else if filepath.Base(filepath.Dir(real)) == "bin" {
			root := filepath.Dir(filepath.Dir(real))
			if strings.Contains(root, "standalone/releases/") || exists(filepath.Join(root, "codex-resources")) || exists(filepath.Join(root, "codex-path")) {
				s.Root = root
				s.Executables[name] = "bin/codex"
			}
		}
	}
	if name != "ccstatusline" {
		target := s.Root
		if fi, e := os.Stat(s.Root); e == nil && fi.IsDir() {
			target = filepath.Join(s.Root, s.Executables[name])
		}
		if err := CheckELF(target, arch); err != nil {
			s.Reason = err.Error()
			return s, nil
		}
	}
	if name == "uv" { // A standalone directory contains unrelated user binaries: only take uv/uvx.
		s.Executables = map[string]string{"uv": "uv"}
		uvx := filepath.Join(filepath.Dir(real), "uvx")
		if CheckELF(uvx, arch) == nil {
			s.Executables["uvx"] = "uvx"
		}
	}
	identity, err := sourceIdentity(s.Root)
	if err == nil && name == "uv" {
		if _, ok := s.Executables["uvx"]; ok {
			second, e := sourceIdentity(filepath.Join(filepath.Dir(real), "uvx"))
			if e != nil {
				return s, e
			}
			sum := sha256.Sum256([]byte(identity + ":" + second))
			identity = hex.EncodeToString(sum[:])[:20]
		}
	}
	if err != nil {
		return s, err
	}
	s.Identity = identity
	if s.Version != "" {
		return s, nil
	}
	cache := filepath.Join(paths.StateDir(), "tools", "versions", identity+".json")
	if data, e := os.ReadFile(cache); e == nil {
		_ = json.Unmarshal(data, &s.Version)
	}
	if s.Version == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		probe := s.Root
		if fi, e := os.Stat(s.Root); e == nil && fi.IsDir() {
			probe = filepath.Join(s.Root, s.Executables[name])
		}
		out, e := exec.CommandContext(ctx, probe, "--version").Output()
		if e != nil {
			return s, fmt.Errorf("%s version: %w", name, e)
		}
		s.Version = version.Extract(string(out))
		if !safeVersion(s.Version) {
			return s, fmt.Errorf("cannot parse %s version", name)
		}
		data, _ := json.Marshal(s.Version)
		_ = atomicfile.Write(cache, data, 0600)
	}
	return s, nil
}

func CheckELF(path, arch string) error {
	f, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("not a native Linux ELF: %s", path)
	}
	defer f.Close()
	machine := elf.EM_X86_64
	if arch == "arm64" {
		machine = elf.EM_AARCH64
	} else if arch != "amd64" {
		return fmt.Errorf("unsupported architecture %s", arch)
	}
	if f.Machine != machine {
		return fmt.Errorf("ELF architecture %s does not match %s", f.Machine, arch)
	}
	if f.OSABI != elf.ELFOSABI_NONE && f.OSABI != elf.ELFOSABI_LINUX {
		return fmt.Errorf("unsupported ELF OS ABI %s", f.OSABI)
	}
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			b, _ := io.ReadAll(p.Open())
			if strings.Contains(string(b), "musl") {
				return errors.New("dynamically linked musl executable is unsupported")
			}
		}
	}
	return nil
}

func exists(p string) bool { _, e := os.Stat(p); return e == nil }
func safeVersion(v string) bool {
	if v == "" {
		return false
	}
	for _, c := range v {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune(".+_-", c)) {
			return false
		}
	}
	return v != "." && v != ".."
}
func sourceIdentity(root string) (string, error) {
	h := sha256.New()
	parents := map[string]bool{}
	var visit func(string, string) error
	visit = func(p, logical string) error {
		fi, err := os.Stat(p)
		if err != nil {
			return err
		}
		v := reflect.ValueOf(fi.Sys())
		if v.Kind() == reflect.Pointer {
			v = v.Elem()
		}
		var dev, ino uint64
		if v.Kind() == reflect.Struct {
			if f := v.FieldByName("Dev"); f.IsValid() {
				dev = f.Convert(reflect.TypeOf(uint64(0))).Uint()
			}
			if f := v.FieldByName("Ino"); f.IsValid() {
				ino = f.Convert(reflect.TypeOf(uint64(0))).Uint()
			}
		}
		fmt.Fprintf(h, "%s:%d:%d:%d:%d;", logical, dev, ino, fi.Size(), fi.ModTime().UnixNano())
		if fi.IsDir() {
			real, err := filepath.EvalSymlinks(p)
			if err != nil {
				return err
			}
			if parents[real] {
				return nil
			}
			parents[real] = true
			defer delete(parents, real)
			entries, err := os.ReadDir(p)
			if err != nil {
				return err
			}
			for _, d := range entries {
				if err = visit(filepath.Join(p, d.Name()), filepath.Join(logical, d.Name())); err != nil {
					return err
				}
			}
		}
		return nil
	}
	err := visit(root, root)
	return hex.EncodeToString(h.Sum(nil))[:20], err
}

// Ensure installs into an immutable identity-qualified version directory. A
// same-version reinstall cannot replace files used by a running session.
func Ensure(root string, s Source) (Entry, error) {
	e := Entry{Source: s}
	if s.Reason != "" {
		return e, nil
	}
	if !safeVersion(s.Version) || !safeVersion(s.Name) {
		return e, errors.New("unsafe tool name/version")
	}
	unlock, err := fslock.Lock(filepath.Join(root, s.Name, ".lock"))
	if err != nil {
		return e, err
	}
	defer unlock()
	e.Directory = s.Version + "-" + s.Identity
	if old, ok := loadVersion(root, s.Name, e.Directory, s.Identity); ok {
		old.Warning, err = activate(root, s.Name, e.Directory)
		return old, err
	}
	tmp, err := os.MkdirTemp(filepath.Join(root, s.Name), ".tmp-")
	if err != nil {
		return e, err
	}
	defer os.RemoveAll(tmp)
	e.Method = "hardlink"
	e.Executables = map[string]string{}
	for k, v := range s.Executables {
		e.Executables[k] = v
	}
	info, err := os.Stat(s.Root)
	if err != nil {
		return e, err
	}
	if info.IsDir() {
		err = copyTree(s.Root, tmp, &e.Method, map[string]bool{})
	} else {
		err = linkOrCopy(s.Root, filepath.Join(tmp, s.Name), &e.Method)
		if err == nil && s.Name == "uv" {
			if _, ok := s.Executables["uvx"]; ok {
				err = linkOrCopy(filepath.Join(filepath.Dir(s.Root), "uvx"), filepath.Join(tmp, "uvx"), &e.Method)
			}
		}
	}
	if err != nil {
		return e, err
	}
	if s.Name == "ccstatusline" {
		if err = writeLauncher(tmp, "dist/ccstatusline.js"); err != nil {
			return e, err
		}
		e.Executables = map[string]string{s.Name: "bin/" + s.Name}
	}
	return e, publish(root, tmp, &e)
}

// writeLauncher runs ccstatusline with the image Node; readlink -f follows the
// RunDir and current symlinks back to the version directory.
func writeLauncher(dir, script string) error {
	bin := filepath.Join(dir, "bin")
	if fi, err := os.Lstat(bin); err == nil && !fi.IsDir() {
		return errors.New("tool source collides with reserved bin directory")
	} else if err != nil {
		if err = os.Mkdir(bin, 0755); err != nil {
			return err
		}
	}
	if err := removeReserved(bin, "ccstatusline"); err != nil {
		return err
	}
	return writeFileSync(filepath.Join(bin, "ccstatusline"), []byte("#!/bin/sh\nexec /usr/local/bin/node \"$(dirname \"$(readlink -f \"$0\")\")/../"+script+"\" \"$@\"\n"), 0755)
}
func copyTree(src, dst string, method *string, parents map[string]bool) error {
	origin, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	return copyTreeFrom(src, dst, method, parents, origin)
}
func copyTreeFrom(src, dst string, method *string, parents map[string]bool, origin string) error {
	real, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	if parents[real] {
		return errors.New("tool source symlink cycle")
	}
	parents[real] = true
	defer delete(parents, real)
	entries, err := os.ReadDir(real)
	if err != nil {
		return err
	}
	for _, d := range entries {
		from := filepath.Join(real, d.Name())
		to := filepath.Join(dst, d.Name())
		if lfi, e := os.Lstat(from); e != nil {
			return e
		} else if lfi.Mode()&os.ModeSymlink != 0 {
			target, e := filepath.EvalSymlinks(from)
			if e != nil {
				return e
			}
			rel, e := filepath.Rel(origin, target)
			if e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				link, e := os.Readlink(from)
				if e != nil {
					return e
				}
				if filepath.IsAbs(link) {
					link, e = filepath.Rel(filepath.Dir(from), target)
					if e != nil {
						return e
					}
				}
				if e = os.Symlink(link, to); e != nil {
					return e
				}
				continue
			}
		}
		fi, err := os.Stat(from)
		if err != nil {
			return err
		}
		if fi.IsDir() {
			if err = os.Mkdir(to, fi.Mode().Perm()|0700); err != nil {
				return err
			}
			if err = copyTreeFrom(from, to, method, parents, origin); err != nil {
				return err
			}
		} else {
			if !fi.Mode().IsRegular() {
				return fmt.Errorf("non-regular tool source %s", from)
			}
			if err = linkOrCopy(from, to, method); err != nil {
				return err
			}
		}
	}
	return nil
}
func linkOrCopy(src, dst string, method *string) error {
	real, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	src = real
	if err := os.Link(src, dst); err == nil {
		return nil
	} else if !errors.Is(err, syscall.EXDEV) && !errors.Is(err, syscall.EPERM) {
		return err
	}
	*method = "copy"
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fi.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	return errors.Join(err, out.Close())
}

// Guest is a command inside this exact version. Managed execs use it so a
// concurrent publish cannot switch the version between refresh and launch.
func (e Entry) Guest(command string) string {
	return path.Join(GuestRoot, e.Name, e.Directory, "bin", command)
}

// Link is the stable container PATH target, resolved through current.
func Link(name, command string) string {
	return path.Join(GuestRoot, name, Current, "bin", command)
}

func (o *Options) defaults() error {
	if o.Arch == "" {
		o.Arch = runtime.GOARCH
	}
	if o.GOOS == "" {
		o.GOOS = runtime.GOOS
	}
	if o.Resolve == nil {
		return errors.New("host resolver required")
	}
	return EnsureRoots()
}

// Prepare publishes every tool the host provides (downloading on macOS)
// without touching a RunDir. Callers run it before taking a workspace lock so
// a following Offline Refresh only links what is already published. Only an
// interrupt is returned; other failures are reported again by Refresh.
func Prepare(o Options) error {
	if err := o.defaults(); err != nil {
		return err
	}
	for _, name := range Names {
		if _, err := prepare(name, o); err != nil {
			return err
		}
	}
	return nil
}

// Refresh updates only command symlinks; the tools root stays in place so bind
// mounts stay valid. A tool that cannot be prepared only affects that tool.
// Tools are prepared (and on macOS downloaded) before the per-RunDir lock is
// taken, so network I/O never blocks other refreshes of the workspace; the
// per-tool locks and atomic publish keep concurrent callers consistent.
// runDir is the host directory holding the container's read-only part
// (container.Info.RunRO): tools/bin and tools.json are written there.
func Refresh(runDir string, o Options) (map[string]Entry, error) {
	if err := o.defaults(); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(runDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err = root.MkdirAll("tools/bin", 0755); err != nil {
		return nil, err
	}
	entries := map[string]Entry{}
	commands := map[string]string{}
	for _, name := range Names {
		e, err := prepare(name, o)
		if err != nil {
			return nil, err
		}
		entries[name] = e
		if e.Directory == "" {
			continue
		}
		for command := range e.Executables {
			commands[command] = Link(name, command)
			if o.UVLinks && name == "uv" && (command == "uv" || command == "uvx") {
				commands[command] = "/usr/local/bin/agentbox-exec"
			}
		}
	}
	sum := sha256.Sum256([]byte(runDir))
	lock, err := fslock.Lock(filepath.Join(paths.LocksDir(), "tools-run-"+hex.EncodeToString(sum[:8])+".lock"))
	if err != nil {
		return nil, err
	}
	defer lock()
	// Preserve conda, which is managed by pkgcfg in the same RunDir.
	for _, command := range []string{"claude", "codex", "grok", "agy", "ccstatusline", "uv", "uvx", "gh"} {
		dst := filepath.Join("tools", "bin", command)
		target := commands[command]
		if target == "" {
			if err := root.Remove(dst); err != nil && !os.IsNotExist(err) {
				return nil, err
			}
			continue
		}
		var random [16]byte
		if _, err = io.ReadFull(rand.Reader, random[:]); err != nil {
			return nil, err
		}
		p := filepath.Join("tools", "bin", ".link-"+hex.EncodeToString(random[:]))
		if err = root.Symlink(target, p); err != nil {
			return nil, err
		}
		if err = root.Rename(p, dst); err != nil {
			root.Remove(p)
			return nil, err
		}
	}
	raw, _ := json.Marshal(entries)
	// Replace metadata atomically; never follow a container-supplied symlink.
	var random [16]byte
	if _, err = io.ReadFull(rand.Reader, random[:]); err != nil {
		return nil, err
	}
	p := ".tools-" + hex.EncodeToString(random[:]) + ".json"
	f, err := root.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return nil, err
	}
	_, err = f.Write(raw)
	err = errors.Join(err, f.Close())
	if err != nil {
		root.Remove(p)
		return nil, err
	}
	if err = root.Rename(p, paths.ToolsJSONName); err != nil {
		root.Remove(p)
		return nil, err
	}

	return entries, nil
}

// prepare resolves and publishes one tool (section 3 of the startup tool
// download plan). A tool the host does not have is unavailable and never
// downloaded. Linux links or copies the host installation; macOS downloads
// Linux artifacts only for tools the host has. Failure falls back to the
// last published version with a warning, or marks only this tool
// unavailable. Only ErrInterrupted is returned as an error.
func prepare(name string, o Options) (Entry, error) {
	if o.Offline {
		// Nothing is downloaded; a start after Prepare stays quiet.
		o.Progress = nil
	}
	var s Source
	var e Entry
	var err error
	daily := name == "uv" || name == "gh"
	// ccstatusline is a platform-independent JS bundle reused from any host.
	local := o.GOOS == "linux" || name == "ccstatusline"
	host := o.Resolve(name)
	if host == "" {
		return Entry{Source: Source{Name: name, Reason: HostMissingReason}, Problem: ProblemHostMissing}, nil
	}
	if local {
		s, err = Resolve(name, host, o.Arch)
	} else if daily {
		// The host binary is not Linux; the release manifest pins the version.
		s = Source{Name: name}
	} else {
		s, err = resolveForeign(name, host)
	}
	if err == nil {
		if s.Reason != "" {
			// The host entry is not a usable installation (for example a
			// wrapper script or an unsupported ccstatusline release).
			return Entry{Source: s, Problem: ProblemUnavailable}, nil
		}
		if local {
			e, err = Ensure(paths.ToolsDir(), s)
		} else {
			e, err = download(name, s.Version, o)
		}
		if err == nil {
			return e, nil
		}
	}
	if errors.Is(err, ErrInterrupted) {
		return Entry{}, err
	}
	network := IsNetwork(err)
	p := newProgress(o.Progress, name, s.Version)
	if old, ok := CurrentEntry(paths.ToolsDir(), name); ok {
		old.Warning = fmt.Sprintf("cannot prepare %s (%v); using currently published version %s", name, err, old.Directory)
		old.Problem = ProblemFallback
		old.Network = network
		if !local {
			p.printf("cannot prepare %s: %v; using previously published version %s", p.label(), err, old.Directory)
			p.printf("hint: %s", MirrorHint)
		}
		return old, nil
	}
	if !local {
		p.printf("cannot prepare %s: %v; %s is unavailable in this session", p.label(), err, name)
		p.printf("hint: %s", MirrorHint)
	}
	return Entry{Source: Source{Name: name, Version: s.Version, Reason: "cannot prepare " + name + ": " + err.Error()}, Problem: ProblemUnavailable, Network: network}, nil
}

// resolveForeign probes a non-Linux host CLI once per binary identity
// (resolved path, dev, inode, size, mtime).
func resolveForeign(name, host string) (Source, error) {
	s := Source{Name: name}
	if host == "" {
		s.Reason = HostMissingReason
		return s, nil
	}
	real, err := filepath.EvalSymlinks(host)
	if err != nil {
		return s, err
	}
	identity, err := sourceIdentity(real)
	if err != nil {
		return s, err
	}
	cache := filepath.Join(paths.StateDir(), "tools", "versions", "host-"+identity+".json")
	if data, e := os.ReadFile(cache); e == nil && json.Unmarshal(data, &s.Version) == nil && safeVersion(s.Version) {
		return s, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, e := exec.CommandContext(ctx, host, "--version").Output()
	if e != nil {
		return s, e
	}
	s.Version = version.Extract(string(out))
	if !safeVersion(s.Version) {
		return s, fmt.Errorf("cannot parse %s host version", name)
	}
	data, _ := json.Marshal(s.Version)
	_ = atomicfile.Write(cache, data, 0600)
	return s, nil
}

// HostCLI skips Agentbox's private shim directory and copies of the running
// binary, including symlink aliases, to avoid recursive tool discovery.
func HostCLI(name string) string {
	self, _ := os.Executable()
	selfInfo, _ := os.Stat(self)
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		if paths.CanonicalDir(dir) == paths.CanonicalDir(paths.ShimDir()) {
			continue
		}
		p := filepath.Join(dir, name)
		fi, err := os.Stat(p)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0111 == 0 {
			continue
		}
		if selfInfo != nil && os.SameFile(fi, selfInfo) {
			continue
		}
		return p
	}
	return ""
}

func removeReserved(dir, name string) error {
	p := filepath.Join(dir, name)
	fi, err := os.Lstat(p)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return fmt.Errorf("tool source collides with reserved directory %s", name)
	}
	return os.Remove(p)
}
