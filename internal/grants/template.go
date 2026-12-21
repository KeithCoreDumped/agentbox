package grants

import (
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"os"
	"runtime"
	"time"
)

// Template is a zero-resource grant with examples for user edits.
func Template(canonical, goos string) string {
	if goos == "" {
		goos = runtime.GOOS
	}
	s := fmt.Sprintf(`# Agentbox workspace grants. Edit before the first managed session.
# Mounts are read-only unless mode = "rw". Apply changes: agentbox grant apply.
workspace = %q

# Starting approval mode for managed sessions. Takes effect on the next
# session; no container change. "full" (default): Claude
# bypassPermissions, Codex approval_policy=never, Grok always-approve.
# "ask": each CLI's own default.
# CLI flags such as --permission-mode still override it.
# permission = "full"

# Network: omitted/default = Docker bridge; proxy = shared TUN sidecar.
# network = "proxy"  # requires [proxy] in config.toml; rootful Docker only

# Machine identity for host-bound licenses. Set both before the container is
# first created. mac_address: unicast, unique among workspaces on this host;
# a change is applied in place by grant apply (network briefly reconnects).
# hostname replaces managed-<project>; a change needs a new container.
# Keep these keys before all tables.
# mac_address = "02:00:00:00:00:01"
# hostname = "license-host"
`, canonical)
	if goos == "linux" {
		s += `
# Share all NVIDIA GPUs, without reservations or memory/compute quotas.
# The injection method (Toolkit or CDI) is set in config.toml [gpu] inject.
# Changes require agentbox grant apply. Keep this key before every table.
# gpu = true

# With gpu = true the host default CUDA Toolkit (/usr/local/cuda, resolved)
# is mounted read-only with CUDA_HOME set. Only to pick another installed
# Toolkit, name its real directory (must contain bin/nvcc). Keep before tables.
# cuda = "/usr/local/cuda-13.2"

# Read-only host conda and package caches (Linux only). Base and prefix env
# files are visible; host .condarc credentials are included. Keep before tables.
# conda = true

# Reuse host uv cache read-only with a per-user writable layer (Linux rootless).
# Requires fuse-overlayfs and fusermount3. Keep before all tables.
# uv = true
`
	}
	s += `
# Optional shared memory limit (GPU default: 2 GiB; otherwise daemon default).
# Positive integer with m/g suffix, at least 64m; Linux maximum is MemTotal.
# Consumes host RAM as used, independently of GPU VRAM. Changes require grant apply.
# shm_size = "4g"

# [[mount]]
# path = "/absolute/shared/data"
# mode = "ro"
`
	if goos == "linux" {
		s += `
# [[device]]
# path = "/dev/ttyUSB0"
# NVIDIA devices must use the top-level gpu key instead.
`
	}
	s += `
# Remote access: inside the container run ssh <name>. Re-read on every
# connection, no grant apply. Traffic bypasses network = "proxy".
# host: ~/.ssh/config alias or user@host[:port]; omit for this host.
# target: workspace path, workspace ID (agentbox list), or container name/ID;
# omit (with host) for the host's shell.
# [[remote]]
# name = "gpu"
# host = "gpu-host"
# target = "~/src/project"
# user = "postgres"                 # optional; non-workspace containers only
# identity = "~/.ssh/id_ed25519"    # optional; or password = "..." (plain text)
# agentbox = "/opt/bin/agentbox"    # optional; found automatically by default
`
	s += `
# Session list changes take effect on the next exec.
# [session]
# env = ["!HF_*"]
# [routing.host_commands]
# claude = ["!mcp"]
`

	return s
}

type FileSummary struct {
	Path     string
	Modified time.Time
	Grant    Grant
	Digest   string
	Err      error
}

func Summary(path, canonical string) FileSummary {
	s := FileSummary{Path: path}
	fi, err := os.Stat(path)
	if err != nil {
		s.Err = err
		return s
	}
	s.Modified = fi.ModTime()
	data, err := os.ReadFile(path)
	if err != nil {
		s.Err = err
		return s
	}
	s.Grant, s.Err = Parse(data, canonical)
	if s.Err == nil {
		s.Digest = Digest(s.Grant)
	}
	return s
}

// Init creates the grant once and never overwrites user edits.
func Init(canonical, profile string) (string, bool, error) {
	path := FilePath(canonical, profile)
	err := atomicfile.Create(path, []byte(Template(canonical, runtime.GOOS)), 0o600)
	if os.IsExist(err) {
		return path, false, nil
	}
	if err != nil {
		return path, false, err
	}
	return path, true, err
}
