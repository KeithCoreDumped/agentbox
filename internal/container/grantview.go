package container

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
)

// This file holds read-only views used by `agentbox grant check|show` and
// `agentbox config show`. Nothing here creates, starts or changes containers.

// CheckGrantPlatform runs the checks create applies to a parsed grant
// beyond the file itself: network = "proxy" needs a valid [proxy] and a
// supported platform, and uv = true needs Linux rootless Docker. Errors the
// user can fix are *ProxyConfigError; other errors mean Docker could not be
// asked.
func CheckGrantPlatform(g grants.Grant) error {
	if g.Network == "proxy" {
		// [proxy] first: it needs no Docker, so it is reported even when
		// the platform cannot be asked.
		if _, err := proxyConfig(); err != nil {
			return err
		}
		if err := checkRootlessNetwork(g.Network); err != nil {
			return err
		}
		if _, err := proxyPlatform(); err != nil {
			return err
		}
	}
	if g.UV {
		if runtime.GOOS != "linux" {
			return &ProxyConfigError{fmt.Errorf("uv = true requires Linux rootless Docker")}
		}
		rootless, err := dockerRootless()
		if err != nil {
			return err
		}
		if !rootless {
			return &ProxyConfigError{fmt.Errorf("uv = true requires Linux rootless Docker")}
		}
	}
	return nil
}

// GrantItem is one row of `agentbox grant show`: a grant key or a
// host-derived resource, its value, and whether the container uses it.
type GrantItem struct {
	Key, Value string
	// Applied is "yes", "no", "unknown", "not created", or "each session"
	// for keys read on every invocation.
	Applied string
	// Host marks resources derived from the host rather than the file.
	Host bool
}

func yesNo(ok bool) string {
	if ok {
		return "yes"
	}
	return "no"
}

// GrantItems compares the parsed grant g with container c (nil when the
// container is not created yet).
func GrantItems(g grants.Grant, c *Info) []GrantItem {
	var out []GrantItem
	add := func(host bool, key, value string, applied func() string) {
		a := "not created"
		if c != nil {
			a = applied()
		}
		out = append(out, GrantItem{Key: key, Value: value, Applied: a, Host: host})
	}
	perm, src := g.EffectivePermission()
	out = append(out, GrantItem{Key: "permission", Value: perm + " (" + src + ")", Applied: "each session"})
	network := g.Network
	if network == "" {
		network = "default"
	}
	add(false, "network", network, func() string {
		return yesNo((c.Labels[LabelNetwork] == "proxy") == (g.Network == "proxy"))
	})
	add(false, "gpu", strconv.FormatBool(g.GPU), func() string {
		if c.GPUState() == GPUUnknown {
			return "unknown"
		}
		return yesNo(c.GPUState() == ExpectedGPU(g.GPU))
	})
	add(false, "shm_size", ExpectedSharedMemory(g), func() string {
		if g.EffectiveShmSize() == 0 {
			return "yes"
		}
		if c.ShmSize == nil {
			return "unknown"
		}
		return yesNo(validateSharedMemory(*c, g) == nil)
	})
	add(false, "uv", strconv.FormatBool(g.UV), func() string {
		return yesNo((c.Labels[uvcache.Label] == "true") == g.UV)
	})
	add(false, "conda", strconv.FormatBool(g.Conda), func() string {
		return yesNo((recordedCondaPrefix(c) != "") == g.Conda)
	})
	if g.CUDA != "" {
		add(false, "cuda", g.CUDA, func() string { return yesNo(c.Labels[LabelCUDA] == g.CUDA) })
	}
	for _, m := range g.Mounts {
		m := m
		add(false, "mount", m.Path+" ("+mountMode(m.Mode)+")", func() string {
			for _, have := range c.LiveMounts() {
				if have.Destination == m.Path && have.Source == m.Path && mountMode(have.Mode) == mountMode(m.Mode) {
					return "yes"
				}
			}
			return "no"
		})
	}
	groups := map[int]bool{}
	for _, gid := range deviceGroups(g.Devices) {
		groups[gid] = true
	}
	for _, d := range g.Devices {
		d := d
		add(false, "device", d.Path, func() string {
			if c.Devices == nil {
				return "unknown"
			}
			for _, have := range *c.Devices {
				if have.PathOnHost == d.Path && have.PathInContainer == d.Path {
					return "yes"
				}
			}
			return "no"
		})
		add(true, "device gid", d.Path+" gid "+strconv.Itoa(d.GID), func() string {
			if !groups[d.GID] {
				return "yes" // the host user's primary group
			}
			for _, have := range c.GroupAdd {
				if have == strconv.Itoa(d.GID) {
					return "yes"
				}
			}
			return "no"
		})
	}

	// Host-derived resources.
	if u, err := containerUser(); err != nil {
		add(true, "user", "unknown: "+err.Error(), func() string { return "unknown" })
	} else {
		add(true, "user", u, func() string {
			if c.User == nil {
				return "unknown"
			}
			return yesNo(*c.User == u)
		})
	}
	var info Info
	if c != nil {
		info = *c
	}
	if s := CUDAStateOf(info, g); s.Applicable {
		host := s.Host
		if host == "" {
			host = "none"
			if s.HostReason != "" {
				host += " (" + s.HostReason + ")"
			}
		}
		add(true, "cuda toolkit", host, func() string {
			if s.Missing {
				return "no"
			}
			return yesNo(s.Mounted == s.Host)
		})
	}
	if g.UV {
		dir, err := resolveUVPython()
		if err != nil {
			add(true, "uv python dir", "unknown: "+err.Error(), func() string { return "unknown" })
		} else {
			add(true, "uv python dir", dir, func() string { return yesNo(c.Labels[uvcache.PythonLabel] == dir) })
		}
	}
	if g.Conda {
		add(true, "conda prefix", g.CondaPrefix, func() string { return yesNo(recordedCondaPrefix(c) == g.CondaPrefix) })
	}
	return out
}

// ProxyApplied reports whether the active sidecar state matches the current
// [proxy] configuration. It never starts the sidecar. An error means the
// comparison could not be made (for example Docker or the proxy image is
// unavailable).
func ProxyApplied() (bool, error) {
	c, err := proxyConfig()
	if err != nil {
		return false, err
	}
	a, _, err := proxy.LoadActive(paths.ProxyDir())
	if err != nil {
		// Never applied, or the active record is unreadable.
		return false, nil
	}
	var t proxyTopology
	if proxy.ReadJSON(filepath.Join(paths.ProxyDir(), "topology.json"), &t) != nil {
		return false, nil
	}
	desired, _, _, err := renderProxy(c, t)
	if err != nil {
		return false, err
	}
	return a.Status == "ready" && desired.Digest == a.Digest, nil
}
