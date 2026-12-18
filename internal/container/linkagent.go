package container

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/linkagent"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
)

var ensureUVLinks = ensureContainerLinks
var openContainerProc = os.OpenRoot

// replaceLinkAgent stops an outdated daemon; tests replace it.
var replaceLinkAgent = linkagent.ReplaceOutdated

// RefreshUVLinks runs after installing a new agentbox binary. A link agent
// still running an earlier build is stopped, and every running container with
// the uv shared cache is registered again through the managed-session path, so
// its endpoint does not stay missing until its next session. Without a daemon,
// or with one running this build, it does nothing. Failures are warnings.
func RefreshUVLinks(w io.Writer) {
	replaced, err := replaceLinkAgent()
	if err != nil {
		fmt.Fprintf(w, "agentbox: %s%v\n", linkagent.WarningPrefix, err)
		return
	}
	if !replaced {
		return
	}
	infos, err := listManaged()
	if err != nil {
		fmt.Fprintf(w, "agentbox: %scannot list containers: %v\n", linkagent.WarningPrefix, err)
		return
	}
	var state *uvcache.State
	for _, c := range infos {
		if c.Labels[uvcache.Label] != "true" || !c.Running() {
			continue
		}
		if state == nil {
			s := ensureUVCache()
			state = &s
		}
		if !state.Active {
			// Sessions skip registration without an active cache, too.
			fmt.Fprintf(w, "agentbox: %s%s\n", uvcache.WarningPrefix, state.Reason)
			return
		}
		// The interpreter install settings come from this process's environment;
		// the next managed call replaces them without closing the endpoint.
		if err := ensureUVLinks(c, *state); err != nil {
			_ = linkagent.Unregister(c.RunRW())
			fmt.Fprintf(w, "agentbox: %s: %s%v\n", c.Name, linkagent.WarningPrefix, err)
		}
	}
}

// InspectUVLinks diagnoses existing infrastructure without repairing it.
func InspectUVLinks(c Info, s uvcache.State) ([]string, error) {
	r, err := linkRegistration(c, s)
	if err != nil {
		return nil, err
	}
	notes, err := linkagent.Inspect(r)
	if err != nil {
		return notes, err
	}
	b, err := runDocker("exec", c.Name, "/usr/local/bin/agentbox-exec", "--uv-check")
	if err != nil {
		return notes, fmt.Errorf("container listener check: %w (%s)", err, strings.TrimSpace(string(b)))
	}
	return notes, nil
}

func parseIDRanges(b []byte) ([]linkagent.IDRange, error) {
	var ranges []linkagent.IDRange
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			return nil, fmt.Errorf("invalid container id map")
		}
		guestStart, e := strconv.ParseUint(fields[0], 10, 32)
		if e != nil {
			return nil, fmt.Errorf("invalid container id map: %w", e)
		}
		start, e := strconv.ParseUint(fields[1], 10, 32)
		if e != nil {
			return nil, e
		}
		count, e := strconv.ParseUint(fields[2], 10, 32)
		if e != nil || count == 0 || start+count > 1<<32 || guestStart+count > 1<<32 {
			return nil, fmt.Errorf("invalid container id range")
		}
		ranges = append(ranges, linkagent.IDRange{Start: start, Count: count})
	}
	return ranges, nil
}
func ensureContainerLinks(c Info, s uvcache.State) error {
	r, e := linkRegistration(c, s)
	if e != nil {
		return e
	}
	r.Python = pythonInstallConfig(c, os.Environ())
	if e := linkagent.Ensure(r); e != nil {
		return e
	}
	b, e := runDocker("exec", c.Name, "/usr/local/bin/agentbox-exec", "--uv-check")
	if e != nil {
		return fmt.Errorf("container listener check: %w (%s)", e, strings.TrimSpace(string(b)))
	}
	return nil
}
func linkRegistration(c Info, s uvcache.State) (linkagent.Registration, error) {
	r := linkagent.Registration{RunDir: c.RunRW(), ContainerID: c.ID, ContainerName: c.Name, Lower: s.Lower, Upper: filepath.Join(paths.UVCacheDir(), s.LowerID, "upper"), SourcePrefix: "archive-v0"}
	// Container binaries and their output are untrusted, including cat and the
	// helper. Read kernel-owned mapping files through a pinned host proc directory.
	b, e := runDocker("inspect", "--format", "{{.State.Pid}}", c.Name)
	if e != nil {
		return r, e
	}
	pid, e := strconv.Atoi(strings.TrimSpace(string(b)))
	if e != nil || pid <= 0 {
		return r, fmt.Errorf("cannot resolve running container host PID")
	}
	proc, e := openContainerProc(filepath.Join("/proc", strconv.Itoa(pid)))
	if e != nil {
		return r, fmt.Errorf("cannot read container host namespace: %w", e)
	}
	defer proc.Close()
	for _, item := range []struct {
		file string
		dst  *[]linkagent.IDRange
		id   int
	}{{"uid_map", &r.UIDs, os.Getuid()}, {"gid_map", &r.GIDs, os.Getgid()}} {
		f, e := proc.Open(item.file)
		if e != nil {
			return r, e
		}
		b, e := io.ReadAll(io.LimitReader(f, 64<<10))
		f.Close()
		if e != nil {
			return r, e
		}
		*item.dst, e = parseIDRanges(b)
		if e != nil {
			return r, e
		}
		// The peer uid contract is rootless container uid 0 -> this host user.
		// Reject a foreign/initial user namespace, including a PID reported in
		// an unsupported daemon PID namespace, instead of accepting broad maps.
		rootMapped := false
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			fields := strings.Fields(line)
			if fields[0] == "0" && fields[1] == strconv.Itoa(item.id) && fields[2] == "1" {
				rootMapped = true
			}
		}
		if !rootMapped {
			return r, fmt.Errorf("container %s does not map root to the host identity; cannot safely register links", item.file)
		}
	}
	live := c.LiveMounts()
	for _, m := range live {
		allowed := false
		if m.Mode != "ro" && m.Type == "bind" && m.Source == m.Destination && (m.Destination == c.Workspace() || !internalToolMount(m, mustHome())) {
			r.Targets = append(r.Targets, linkagent.Mapping{Guest: m.Destination, Host: m.Source})
			allowed = true
		}
		if m.Mode != "ro" && m.Type == "volume" && m.Source == homes.VolumeName && m.Destination == mustHome() {
			var configured *homes.Mount
			for i := range c.HostMounts {
				x := &c.HostMounts[i]
				if x.Type == "volume" && x.Source == homes.VolumeName && x.Target == m.Destination && x.Subpath == homes.HomeRel(c.WorkspaceID()) {
					configured = x
					break
				}
			}
			if configured == nil {
				return r, fmt.Errorf("HOME volume subpath is missing")
			}
			b, e := runDocker("volume", "inspect", "--format", "{{.Mountpoint}}", homes.VolumeName)
			if e != nil {
				return r, e
			}
			root := strings.TrimSpace(string(b))
			if !filepath.IsAbs(root) {
				return r, fmt.Errorf("invalid HOME volume mountpoint")
			}
			r.Targets = append(r.Targets, linkagent.Mapping{Guest: m.Destination, Host: filepath.Join(root, configured.Subpath)})
			allowed = true
		}
		if !allowed {
			r.Excluded = append(r.Excluded, m.Destination)
		}
	}
	if len(r.Targets) == 0 {
		return r, fmt.Errorf("container has no registered linkable mounts")
	}
	return r, nil
}
