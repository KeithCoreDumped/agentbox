// Package confighint names the check command for a configuration error:
// `agentbox doctor` for workspace list errors, `agentbox grant check` for
// other grant errors, and `agentbox config check` for the global config.toml.
package confighint

import (
	"errors"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
)

const (
	Doctor = "agentbox doctor"
	Config = "agentbox config check"
	Grant  = "agentbox grant check"
)

// loadConfig is replaced by tests.
var loadConfig = config.Load

// Command returns the check command that reports err.
func Command(err error) string {
	if err == nil {
		return Config
	}
	var listErr *grants.SessionListError
	if errors.As(err, &listErr) {
		return Doctor
	}
	var fileErr *grants.FileError
	if errors.As(err, &fileErr) || strings.HasPrefix(err.Error(), "workspace grant:") {
		return Grant
	}
	var proxyErr *container.ProxyConfigError
	if !errors.As(err, &proxyErr) {
		return Config
	}
	// A proxy error comes from a grant that selects network = "proxy" (or
	// uv = true). It belongs to config.toml when [proxy] itself is invalid.
	msg := proxyErr.Error()
	if strings.Contains(msg, "mihomo rejected") || strings.Contains(msg, "subnet migration") {
		return Config
	}
	cfg, cerr := loadConfig()
	if cerr != nil {
		return Config
	}
	if cfg.Proxy != nil {
		if proxy.Validate(*cfg.Proxy) != nil {
			return Config
		}
		if _, rerr := proxy.Render(*cfg.Proxy); rerr != nil {
			return Config
		}
	}
	return Grant
}
