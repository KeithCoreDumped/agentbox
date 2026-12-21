// Package grants loads per-workspace extra mounts and devices
// (docs/design/grants.md) and the session approval default (docs/design/agent-config.md §5).
// Grant files live under ~/.config/agentbox/workspaces/, never in the
// project directory.
package grants

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// MountModeRO is the default bind-mount mode (docs/design/grants.md §2).
const (
	MountModeRO = "ro"
	MountModeRW = "rw"
)

// Approval defaults for managed sessions (docs/design/agent-config.md §5). An omitted
// key or a missing file means PermissionFull.
const (
	PermissionFull = "full"
	PermissionAsk  = "ask"
)

// Permission sources recorded in session logs (docs/design/host-state-and-logging.md §4).
const (
	PermissionSourceDefault   = "default"
	PermissionSourceWorkspace = "workspace"
)

// SnapshotName is the create-time record under run/<container>/.
const SnapshotName = "grants.json"

// hostHome supplies the container's HOME. Tests replace it to exercise
// mount relationships without depending on the developer's home path.
var hostOS = runtime.GOOS

// hostUV finds the host uv the tool layer would reuse; uv = true requires it.
var hostUV = func() string { return tools.HostCLI("uv") }

// ErrHostUVMissing rejects uv = true on a host without uv.
var ErrHostUVMissing = errors.New("uv = true requires uv on the host PATH; install uv on the host or remove uv = true")

var hostHome = func() (string, error) {
	_, home, err := platform.HostUser()
	return home, err
}

// FileError wraps a grant-file path with the underlying parse or
// validation failure so list/doctor can name the file.
type FileError struct {
	Path string
	Err  error
}

func (e *FileError) Error() string {
	if e.Path == "" {
		return e.Err.Error()
	}
	return e.Path + ": " + e.Err.Error()
}

func (e *FileError) Unwrap() error { return e.Err }

// SessionListError identifies errors in the workspace session and routing sections.
type SessionListError struct{ Err error }

func (e *SessionListError) Error() string { return e.Err.Error() }
func (e *SessionListError) Unwrap() error { return e.Err }

func listSection(key string) bool {
	section, _, _ := strings.Cut(key, ".")
	return section == "session" || section == "routing"
}

// Mount is one [[mount]] entry after validation and defaulting.
type Mount struct {
	Path string
	Mode string
	// File reports a regular-file source (otherwise a directory), as seen
	// at validation. It selects the mount point type inside the HOME
	// volume and is not part of the digest or the snapshot.
	File bool
}

// Device is one [[device]] entry after validation. GID is the host
// group of the node, used for docker --group-add.
type Device struct {
	Path string
	GID  int
}

// Grant is the normalized extra-resource set for one workspace, plus
// the approval default as written in the file ("" when omitted).
// Permission is read on every exec and never part of the digest.
type Grant struct {
	ShmSize int64
	// GPU enables NVIDIA GPU access. GPUCDI is host configuration, not part
	// of the grant file: Load sets it from config.toml [gpu] inject = "cdi"
	// to select CDI injection instead of the Toolkit's --gpus. It never
	// enters the digest; actual-request drift covers changes.
	GPU        bool
	GPUCDI     bool
	UV         bool
	Conda      bool
	Network    string
	Workspace  string
	Permission string
	// Remote lists the [[remote]] bridge grants. Like Permission it is
	// runtime authorization: never part of the digest or of Empty.
	Remote  []RemoteGrant
	Mounts  []Mount
	Devices []Device
	// CUDA is the explicit Toolkit directory from the cuda key; "" selects
	// the host default at create time (see CUDAToolkit).
	CUDA string
	// CondaPrefix is the resolved host prefix when Conda is set: the prefix
	// recorded by the existing container, otherwise the discovered one. It is
	// host state, not part of the digest.
	CondaPrefix string
	// MACAddress is the normalized mac_address ("" when unset). It is not
	// part of the digest: the container's actual MAC is compared instead and
	// a change is applied by reconnecting the network in place.
	MACAddress string
	// Hostname is the normalized hostname override ("" selects the derived
	// display hostname). It enters the digest only when set.
	Hostname string
}

// GPU modes: off, or on with the host's configured injection method.
const (
	GPUOff     = "off"
	GPUToolkit = "toolkit"
	GPUCDI     = "cdi"
)

// GPUMode returns GPUOff, GPUToolkit or GPUCDI.
func (g Grant) GPUMode() string {
	switch {
	case g.GPUCDI:
		return GPUCDI
	case g.GPU:
		return GPUToolkit
	}
	return GPUOff
}

// EffectivePermission returns the approval default and its source.
func (g Grant) EffectivePermission() (permission, source string) {
	if g.Permission == "" {
		return PermissionFull, PermissionSourceDefault
	}
	return g.Permission, PermissionSourceWorkspace
}

// Empty reports whether g requests no extra resources.
func (g Grant) Empty() bool {
	return len(g.Mounts) == 0 && len(g.Devices) == 0 && g.Network != "proxy" && !g.GPU && !g.Conda && !g.UV && g.ShmSize == 0 && g.CUDA == "" && g.MACAddress == "" && g.Hostname == ""
}

// FilePath is ~/.config/agentbox/workspaces/<project>-<short-hash>.toml
// (docs/design/grants.md §1). project and short-hash match the container name.
func FilePath(canonical, profile string) string {
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	name := workspace.Project(canonical) + "-" + workspace.ShortID(canonical, profile) + ".toml"
	return filepath.Join(paths.WorkspacesConfigDir(), name)
}

// gpuInject reads the host GPU injection method; tests replace it.
var gpuInject = config.LoadGPUInject

// Load reads and validates the grant file for (canonical, profile).
// GPUCDI comes from config.toml (see Grant).
// A missing file is an empty grant, not an error.
func Load(canonical, profile string) (Grant, error) { return LoadWithConda(canonical, profile, "") }

// LoadWithConda validates against the existing container prefix when available.
func LoadWithConda(canonical, profile, recordedPrefix string) (Grant, error) {
	path := FilePath(canonical, profile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Grant{}, nil
	}
	if err != nil {
		return Grant{}, &FileError{Path: path, Err: err}
	}
	g, err := parseWithConda(data, canonical, recordedPrefix)
	if err != nil {
		return Grant{}, &FileError{Path: path, Err: err}
	}
	if g.GPU {
		inject, err := gpuInject()
		if err != nil {
			return Grant{}, err
		}
		g.GPUCDI = inject == config.GPUInjectCDI
	}
	return g, nil
}

// loadDecoded reads session settings without checking grant resource paths.
func loadDecoded(canonical, profile string) (fileTOML, error) {
	path := FilePath(canonical, profile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fileTOML{}, nil
	}
	if err != nil {
		return fileTOML{}, &FileError{Path: path, Err: err}
	}
	f, err := decode(data, canonical)
	if err != nil {
		return fileTOML{}, &FileError{Path: path, Err: err}
	}
	return f, nil
}

// LoadLists reads the workspace list layer even when mount sources are unavailable.
func LoadLists(canonical, profile string) (config.Lists, error) {
	f, err := loadDecoded(canonical, profile)
	return f.Lists, err
}

// LoadPermission reads the approval default without checking grant resource paths.
func LoadPermission(canonical, profile string) (permission, source string, err error) {
	f, err := loadDecoded(canonical, profile)
	if err != nil {
		return "", "", err
	}
	permission, source = Grant{Permission: f.Permission}.EffectivePermission()
	return permission, source, nil
}

// LoadNetwork reads the configured network without validating resource paths.
func LoadNetwork(canonical, profile string) (string, error) {
	f, err := loadDecoded(canonical, profile)
	return f.Network, err
}

type fileTOML struct {
	Lists      config.Lists   `toml:"-"`
	Session    toml.Primitive `toml:"session"`
	Routing    toml.Primitive `toml:"routing"`
	ShmSize    *string        `toml:"shm_size"`
	CUDA       *string        `toml:"cuda"`
	MACAddress *string        `toml:"mac_address"`
	Hostname   *string        `toml:"hostname"`
	GPU        bool           `toml:"gpu"`
	UV         bool           `toml:"uv"`
	Conda      bool           `toml:"conda"`
	Network    string         `toml:"network"`
	Workspace  string         `toml:"workspace"`
	Permission string         `toml:"permission"`
	Mounts     []mountTOML    `toml:"mount"`
	Devices    []deviceTOML   `toml:"device"`
	Remote     []remoteTOML   `toml:"remote"`
	remote     []RemoteGrant
	mac        string
	hostname   string
}

type mountTOML struct {
	Path string `toml:"path"`
	Mode string `toml:"mode"`
}

type deviceTOML struct {
	Path string `toml:"path"`
}

// decode is the first parse step: TOML syntax, unknown keys, the
// workspace field and permission. It does not touch the host, so a
// grant whose mount sources vanished still yields its permission.
func decode(data []byte, canonical string) (fileTOML, error) {
	// Inspect the top-level GPU value separately so type errors identify the
	// key without echoing potentially sensitive TOML source text.
	var raw map[string]any
	if _, err := toml.Decode(string(data), &raw); err == nil {
		for _, resource := range []string{"shm_size", "cuda", "mac_address", "hostname"} {
			if value, exists := raw[resource]; exists {
				if _, ok := value.(string); !ok {
					return fileTOML{}, fmt.Errorf("%s must be a string", resource)
				}
			}
		}
		if _, exists := raw["ssh"]; exists {
			return fileTOML{}, ErrSSHRenamed
		}
		if value, exists := raw["gpu"]; exists {
			if s, ok := value.(string); ok && (s == GPUToolkit || s == GPUCDI) {
				return fileTOML{}, fmt.Errorf(`gpu must be a boolean; the injection method moved to config.toml: set gpu = true here and, for CDI, [gpu] inject = "cdi" in config.toml`)
			}
		}
		for _, resource := range []string{"gpu", "conda", "uv"} {
			if value, exists := raw[resource]; exists {
				if _, ok := value.(bool); !ok {
					return fileTOML{}, fmt.Errorf("%s must be a boolean", resource)
				}
			}
		}
	}
	var f fileTOML
	md, err := toml.Decode(string(data), &f)
	if err != nil {
		var parse toml.ParseError
		if errors.As(err, &parse) {
			problem := fmt.Errorf("invalid TOML at line %d, column %d", parse.Position.Line, parse.Position.Col)
			if listSection(parse.LastKey) {
				return fileTOML{}, &SessionListError{Err: problem}
			}
			return fileTOML{}, problem
		}
		return fileTOML{}, fmt.Errorf("invalid grant value type")
	}
	if md.IsDefined("session") {
		if err := md.PrimitiveDecode(f.Session, &f.Lists.Session); err != nil {
			return fileTOML{}, &SessionListError{Err: errors.New("session: invalid value type")}
		}
	}
	if md.IsDefined("routing") {
		if err := md.PrimitiveDecode(f.Routing, &f.Lists.Routing); err != nil {
			return fileTOML{}, &SessionListError{Err: errors.New("routing: invalid value type")}
		}
	}
	if keys := md.Undecoded(); len(keys) > 0 {
		var problems []string
		listError := false
		for _, key := range keys {
			listError = listError || listSection(key[0])
			problem := "unknown grant key " + key.String()
			if len(key) > 1 && (key[len(key)-1] == "gpu" || key[len(key)-1] == "conda" || key[len(key)-1] == "uv" || key[len(key)-1] == "shm_size" || key[len(key)-1] == "cuda" || key[len(key)-1] == "mac_address" || key[len(key)-1] == "hostname") {
				problem += "; " + key[len(key)-1] + " 须移到所有表之前 (move " + key[len(key)-1] + " before all tables)"
			}
			problems = append(problems, problem)
		}
		var err error = errors.New(strings.Join(problems, "; "))
		if listError {
			err = &SessionListError{Err: err}
		}
		return fileTOML{}, err
	}
	if f.Workspace != canonical {
		return fileTOML{}, fmt.Errorf("workspace field %q does not match %s", f.Workspace, canonical)
	}
	if md.IsDefined("permission") && f.Permission != PermissionFull && f.Permission != PermissionAsk {
		return fileTOML{}, fmt.Errorf("permission must be %q or %q", PermissionFull, PermissionAsk)
	}
	if md.IsDefined("network") && f.Network != "default" && f.Network != "proxy" {
		return fileTOML{}, fmt.Errorf("network must be default or proxy")
	}
	if err := errors.Join(f.Lists.Validate()...); err != nil {
		return fileTOML{}, &SessionListError{Err: err}
	}
	if f.remote, err = validateRemote(f.Remote); err != nil {
		return fileTOML{}, err
	}
	if f.MACAddress != nil {
		if f.mac, err = ParseMAC(*f.MACAddress); err != nil {
			return fileTOML{}, err
		}
	}
	if f.Hostname != nil {
		if f.hostname, err = ParseHostname(*f.Hostname); err != nil {
			return fileTOML{}, err
		}
	}
	return f, nil
}

// Parse decodes a grant TOML document and applies mount and device
// rules (docs/design/grants.md §§2–3).
// canonical is the workspace path the file must name.
func Parse(data []byte, canonical string) (Grant, error) { return parseWithConda(data, canonical, "") }

func parseWithConda(data []byte, canonical, recordedPrefix string) (Grant, error) {
	f, err := decode(data, canonical)
	if err != nil {
		return Grant{}, err
	}
	if f.GPU && hostOS != "linux" {
		return Grant{}, errors.New("gpu = true is only supported on Linux hosts")
	}
	var shm int64
	if f.ShmSize != nil {
		shm, err = parseShmSize(*f.ShmSize, hostOS)
		if err != nil {
			return Grant{}, err
		}
	}
	g := Grant{ShmSize: shm, UV: f.UV, Conda: f.Conda, GPU: f.GPU, Workspace: canonical, Permission: f.Permission, Network: f.Network, Remote: f.remote, MACAddress: f.mac, Hostname: f.hostname}
	if f.UV && hostOS != "linux" {
		return Grant{}, errors.New("uv = true is only supported on Linux hosts")
	}
	if f.UV && hostUV() == "" {
		// The tool layer only passes through the host uv and never
		// downloads one; without it the shared cache has no uv to serve.
		return Grant{}, ErrHostUVMissing
	}
	if f.Conda {
		if hostOS != "linux" {
			return Grant{}, errors.New("conda = true is only supported on Linux hosts")
		}
		prefix, err := pkgcfg.FindCondaPrefix(recordedPrefix)
		if err != nil {
			return Grant{}, err
		}
		g.CondaPrefix = prefix
	}
	seen := make([]string, 0, len(f.Mounts))
	for _, m := range f.Mounts {
		norm, err := validateMount(m, canonical, seen)
		if err != nil {
			return Grant{}, err
		}
		g.Mounts = append(g.Mounts, norm)
		seen = append(seen, norm.Path)
	}
	if len(f.Devices) > 0 && hostOS != "linux" {
		return Grant{}, fmt.Errorf("[[device]] is only supported on Linux hosts; Docker on this platform cannot pass through host device nodes")
	}
	seenDev := map[string]bool{}
	for _, d := range f.Devices {
		norm, err := validateDevice(d)
		if err != nil {
			return Grant{}, err
		}
		if seenDev[norm.Path] {
			return Grant{}, fmt.Errorf("grant device %q is listed more than once", norm.Path)
		}
		seenDev[norm.Path] = true
		g.Devices = append(g.Devices, norm)
	}
	if f.CUDA != nil {
		if g.CUDA, err = parseCUDA(*f.CUDA, g); err != nil {
			return Grant{}, err
		}
	}
	return g, nil
}

func validateMount(m mountTOML, workspaceRoot string, others []string) (Mount, error) {
	if m.Path == "" {
		return Mount{}, errors.New("[[mount]] path is empty")
	}
	mode := m.Mode
	if mode == "" {
		mode = MountModeRO
	}
	if mode != MountModeRO && mode != MountModeRW {
		return Mount{}, fmt.Errorf("grant mount %q: mode must be %q or %q", m.Path, MountModeRO, MountModeRW)
	}
	if err := checkAbsoluteCanonical(m.Path, "grant mount"); err != nil {
		return Mount{}, err
	}
	fi, err := os.Lstat(m.Path)
	if err != nil {
		return Mount{}, fmt.Errorf("grant mount %q: %w", m.Path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return Mount{}, fmt.Errorf("grant mount %q is a symlink; rewrite the grant file with the canonical path", m.Path)
	}
	if !fi.IsDir() && !fi.Mode().IsRegular() {
		return Mount{}, fmt.Errorf("grant mount %q must be a directory or regular file", m.Path)
	}
	if reason := rejectedSource(m.Path); reason != "" {
		return Mount{}, fmt.Errorf("grant mount %q is not allowed (%s)", m.Path, reason)
	}
	if dirs := platform.DockerShareableDirs(); len(dirs) > 0 && !underAny(m.Path, dirs) {
		return Mount{}, fmt.Errorf("grant mount %q is outside Docker-shareable directories (%s)",
			m.Path, strings.Join(dirs, ", "))
	}
	if overlap(m.Path, workspaceRoot) {
		return Mount{}, fmt.Errorf("grant mount %q overlaps the workspace root %s", m.Path, workspaceRoot)
	}
	home, err := hostHome()
	if err != nil {
		return Mount{}, fmt.Errorf("grant mount %q: host HOME: %w", m.Path, err)
	}
	// Nested mounts are supported inside the named home volume. An
	// ancestor would hide the volume itself, so only that direction is
	// prohibited.
	if workspace.Covers(m.Path, home) {
		return Mount{}, fmt.Errorf("grant mount %q overlaps reserved path %s", m.Path, home)
	}
	// CLI state and the tool update mounts live in the HOME volume; a
	// grant at, above or below them would hide them or clash with them.
	if homes.CoversCLIState(m.Path, home) {
		return Mount{}, fmt.Errorf("grant mount %q covers CLI state or a tool update directory under %s", m.Path, home)
	}
	if overlap(m.Path, paths.GuestRunDir) {
		return Mount{}, fmt.Errorf("grant mount %q overlaps reserved path %s", m.Path, paths.GuestRunDir)
	}
	for _, other := range others {
		if overlap(m.Path, other) {
			return Mount{}, fmt.Errorf("grant mounts %q and %q overlap (one is an ancestor of the other)", other, m.Path)
		}
	}
	return Mount{Path: m.Path, Mode: mode, File: fi.Mode().IsRegular()}, nil
}

func validateDevice(d deviceTOML) (Device, error) {
	if d.Path == "" {
		return Device{}, errors.New("[[device]] path is empty")
	}
	if strings.HasPrefix(d.Path, "/dev/nvidia") {
		return Device{}, nvidiaDeviceError(d.Path)
	}
	if err := checkAbsoluteCanonical(d.Path, "grant device"); err != nil {
		return Device{}, err
	}
	fi, err := os.Lstat(d.Path)
	if err != nil {
		return Device{}, fmt.Errorf("grant device %q: %w", d.Path, err)
	}
	if !isCharOrBlock(fi) {
		return Device{}, fmt.Errorf("grant device %q is not a character or block device", d.Path)
	}
	if isNVIDIADevice(fi) {
		return Device{}, nvidiaDeviceError(d.Path)
	}
	gid, err := fileGID(fi)
	if err != nil {
		return Device{}, fmt.Errorf("grant device %q: %w", d.Path, err)
	}
	return Device{Path: d.Path, GID: gid}, nil
}

func nvidiaDeviceError(path string) error {
	return fmt.Errorf("grant device %q is an NVIDIA device: remove its [[device]] entry and add gpu = true before all tables (在所有表之前)", path)
}

func checkAbsoluteCanonical(path, kind string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s %q must be an absolute path", kind, path)
	}
	// docker -v and --device split their specs on ':'.
	if strings.Contains(path, ":") {
		return fmt.Errorf("%s %q must not contain ':'", kind, path)
	}
	canon, err := workspace.Canonicalize(path)
	if err != nil {
		return fmt.Errorf("%s %q: %w", kind, path, err)
	}
	if canon != path {
		return fmt.Errorf("%s %q is not canonical (resolves to %s)", kind, path, canon)
	}
	return nil
}

func isCharOrBlock(fi os.FileInfo) bool {
	mode := fi.Mode()
	if mode&os.ModeDevice == 0 {
		return false
	}
	return true
}

// Digest is a sha256 of the normalized grant: mounts sorted by path
// (with mode), then devices sorted by path (with the owning gid that
// create passes to --group-add). Order in the file does not matter
// (docs/design/grants.md §5). Permission is deliberately excluded: it applies on
// every exec and never makes a container stale; so are the [[remote]] entries
// and mac_address (changed in place by reconnecting the network). hostname
// is included only when set, so grants without it keep their digest.
func Digest(g Grant) string {
	var b strings.Builder
	b.WriteString("v1\n")
	if g.ShmSize != 0 {
		fmt.Fprintf(&b, "shm %d\n", g.ShmSize)
	}
	if g.Network == "proxy" {
		b.WriteString("network proxy\n")
	}
	if g.GPU {
		b.WriteString("gpu all\n")
	}
	if g.CUDA != "" {
		fmt.Fprintf(&b, "cuda %s\n", g.CUDA)
	}
	if g.UV {
		b.WriteString("uv host\n")
	}
	if g.Conda {
		b.WriteString("conda host\n")
	}
	if g.Hostname != "" {
		fmt.Fprintf(&b, "hostname %s\n", g.Hostname)
	}
	mounts := append([]Mount(nil), g.Mounts...)
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].Path < mounts[j].Path })
	for _, m := range mounts {
		b.WriteString("mount ")
		b.WriteString(m.Path)
		b.WriteByte(' ')
		b.WriteString(m.Mode)
		b.WriteByte('\n')
	}
	devices := append([]Device(nil), g.Devices...)
	sort.Slice(devices, func(i, j int) bool { return devices[i].Path < devices[j].Path })
	for _, d := range devices {
		b.WriteString("device ")
		b.WriteString(d.Path)
		b.WriteByte(' ')
		b.WriteString(strconv.Itoa(d.GID))
		b.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// EmptyDigest is Digest of an empty grant — also the value used when a
// container has no agentbox.grants-digest label (docs/design/grants.md §5).
func EmptyDigest() string { return Digest(Grant{}) }

// ConfiguredWritableMounts reads declared writable sources without requiring
// the mount sources to exist or discovering host package-manager binaries.
func ConfiguredWritableMounts(root, profile string, input *hostinput.Reader) ([]string, error) {
	data, err := hostinput.ReadFile(input, FilePath(root, profile), hostinput.MaxConfigSize)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cfg, err := decode(data, root)
	if err != nil {
		return nil, err
	}
	var mounts []string
	for _, mount := range cfg.Mounts {
		if mount.Mode == MountModeRW {
			if !filepath.IsAbs(mount.Path) || filepath.Clean(mount.Path) != mount.Path {
				return nil, errors.New("invalid writable grant path")
			}
			mounts = append(mounts, mount.Path)
		}
	}
	return mounts, nil
}
