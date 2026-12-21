package container

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"syscall"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/linkagent"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
)

var refreshRunTools = refreshRuntime
var ensureUVCache = uvcache.Ensure

// prepareStartTools runs before the provisioning lock; tests replace it.
var prepareStartTools = prepareTools

// RefreshRuntime is shared by starts and managed invocations. Fixed mount
// roots and generated config entrypoints make host updates visible in place.
// Managed invocations call it without the provisioning lock and may download;
// starts under that lock refresh offline (see prepareTools).
func RefreshRuntime(c Info, readers ...*hostinput.Reader) (map[string]tools.Entry, pkgcfg.Report, error) {
	return refreshRunTools(c, false, readers...)
}

func toolOptions(arch string) (tools.Options, error) {
	cfg, err := config.Load()
	if err != nil {
		return tools.Options{}, err
	}
	m, _ := release.LoadCached()
	return tools.Options{Arch: arch, Resolve: tools.HostCLI, Mirrors: cfg.Tools.Mirrors, Manifest: m, Progress: os.Stderr}, nil
}

// prepareTools publishes (on macOS downloads) the tools a start of c needs,
// or of a container created from image when c is nil, before the caller
// takes the provisioning lock: a slow download must not block other calls
// for the workspace. Only an interrupt is returned; the offline refresh at
// start reports anything else, and the next managed invocation retries.
func prepareTools(c *Info, image string) error {
	arch := ""
	if c != nil {
		arch = c.Labels["agentbox.tool-arch"]
	} else if a, err := imageArchitecture(image); err == nil {
		arch = a
	} else {
		return nil
	}
	o, err := toolOptions(arch)
	if err != nil {
		return nil
	}
	if err := tools.Prepare(o); errors.Is(err, tools.ErrInterrupted) {
		return err
	}
	return nil
}

func refreshRuntime(c Info, offline bool, readers ...*hostinput.Reader) (map[string]tools.Entry, pkgcfg.Report, error) {
	o, err := toolOptions(c.Labels["agentbox.tool-arch"])
	if err != nil {
		return nil, pkgcfg.Report{}, err
	}
	o.UVLinks = c.Labels[uvcache.Label] == "true"
	o.Offline = offline
	entries, err := tools.Refresh(c.RunRO(), o)
	if errors.Is(err, tools.ErrInterrupted) {
		// The user stopped a download; do not continue the invocation.
		return nil, pkgcfg.Report{}, err
	}
	if err != nil {
		// Tool preparation never blocks a start; only invoking a tool fails.
		entries = map[string]tools.Entry{}
		for _, name := range tools.Names {
			entries[name] = tools.Entry{Source: tools.Source{Name: name, Reason: "cannot prepare host tools: " + err.Error()}}
		}
	}
	var conda *pkgcfg.CondaInfo
	if raw := c.Labels[pkgcfg.CondaLabel]; raw != "" {
		recorded, err := pkgcfg.ParseCondaLabel(raw)
		if err != nil {
			return nil, pkgcfg.Report{}, err
		}
		if _, err = pkgcfg.FindCondaPrefix(recorded.Prefix); err != nil {
			return nil, pkgcfg.Report{}, err
		}
		conda = recorded
	}
	if err := checkUVPythonSource(c); err != nil {
		return nil, pkgcfg.Report{}, err
	}
	input := hostinput.First(readers)
	if input == nil {
		input = HostInput()
	}
	opts := pkgcfg.Options{Conda: conda, Input: input}
	var warning string
	if c.Labels[uvcache.Label] == "true" {
		opts.UVCacheDir = uvcache.GuestMerged
		opts.UVLinkMode = "hardlink"
		if s := ensureUVCache(input); !s.Active {
			_ = linkagent.Unregister(c.RunRW())
			warning = uvcache.WarningPrefix + s.Reason
			if s.MountRetained {
				return entries, pkgcfg.Report{Warnings: []string{warning}}, fmt.Errorf("%scannot invalidate previous cache view: %s; restore the host cache/FUSE dependencies and retry", uvcache.WarningPrefix, s.Reason)
			}
		} else if c.Running() {
			if err := ensureUVLinks(c, s); err != nil {
				_ = linkagent.Unregister(c.RunRW())
				warning = linkagent.WarningPrefix + err.Error()
			}
		}
	}
	report, err := pkgcfg.Refresh(c.RunRO(), opts)
	if warning != "" {
		report.Warnings = append(report.Warnings, warning)
	}
	return entries, report, err
}

// ToolRecords reads only a small report; entries are container-controlled and
// are never used as host filesystem paths.
func ToolRecords(c Info) map[string]tools.Entry {
	root, err := os.OpenRoot(c.RunRO())
	if err != nil {
		return nil
	}
	defer root.Close()
	f, err := root.OpenFile(paths.ToolsJSONName, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() || fi.Size() > 1<<20 {
		return nil
	}
	var entries map[string]tools.Entry
	_ = json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&entries)
	return entries
}

// RecordedCondaPrefix is the conda prefix fixed when c was created, or "".
// Grant validation must use it so a host change cannot select another prefix.
func RecordedCondaPrefix(c *Info) string { return recordedCondaPrefix(c) }

func recordedCondaPrefix(c *Info) string {
	if c != nil {
		if info, err := pkgcfg.ParseCondaLabel(c.Labels[pkgcfg.CondaLabel]); err == nil && info != nil {
			return info.Prefix
		}
	}
	return ""
}

// detectConda reads package caches for the grant's fixed prefix and rejects
// conda mounts that overlap another bind mount of the planned container.
func detectConda(g grants.Grant, workspace, runDir, home string) (*pkgcfg.CondaInfo, error) {
	info, err := pkgcfg.DetectConda(g.CondaPrefix)
	if err != nil {
		return nil, err
	}
	var reserved []string
	for _, m := range plannedMounts(g, workspace, runDir, home) {
		if m.Type == "bind" {
			reserved = append(reserved, m.Destination)
		}
	}
	if err := info.CheckOverlap(reserved); err != nil {
		return nil, err
	}
	return info, nil
}

func recordedCondaMounts(c *Info) []LiveMount {
	var out []LiveMount
	if c != nil {
		if info, err := pkgcfg.ParseCondaLabel(c.Labels[pkgcfg.CondaLabel]); err == nil && info != nil {
			for _, m := range info.Mounts {
				out = append(out, LiveMount{Type: "bind", Source: m.Path, Destination: m.Path, Mode: "ro"})
			}
		}
	}
	return out
}

func imageArchitecture(image string) (string, error) {
	b, err := runDocker("image", "inspect", "--format", "{{.Architecture}}", image)
	if err != nil {
		return "", err
	}
	a := strings.TrimSpace(string(b))
	if a != "amd64" && a != "arm64" {
		return "", fmt.Errorf("unsupported Linux image architecture")
	}
	return a, nil
}
func toolArch(arch string) string {
	if arch != "" {
		return arch
	}
	return runtime.GOARCH
}

// RefreshRuntimeOffline refreshes tools from the host cache only.
func RefreshRuntimeOffline(c Info, readers ...*hostinput.Reader) (map[string]tools.Entry, pkgcfg.Report, error) {
	return refreshRunTools(c, true, readers...)
}
