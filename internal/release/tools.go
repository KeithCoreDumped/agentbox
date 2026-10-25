package release

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/KeithCoreDumped/agentbox/environment"
)

// DefaultTools returns an independent copy of release-pinned fallback metadata.
// The environment manifest publisher and host downloader share this table.
func DefaultTools() map[string]Tool {
	var tools map[string]Tool
	if e := json.Unmarshal(environment.ToolsJSON, &tools); e != nil {
		panic("invalid embedded environment/tools.json")
	}
	return tools
}

func ValidateTools(tools map[string]Tool) error {
	for name, t := range tools {
		if strings.TrimSpace(t.Version) == "" {
			return fmt.Errorf("tool %s is missing its pinned version", name)
		}
		for _, platform := range []string{"linux/amd64", "linux/arm64"} {
			a, ok := t.Artifacts[platform]
			if !ok {
				return fmt.Errorf("tool %s is missing %s artifact", name, platform)
			}
			u, e := url.Parse(a.URL)
			if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
				return fmt.Errorf("tool %s has an invalid artifact URL", name)
			}
			b, e := hex.DecodeString(a.SHA256)
			if e != nil || len(b) != 32 {
				return fmt.Errorf("tool %s has an invalid SHA256 for %s", name, platform)
			}
		}
	}
	return nil
}

// PinnedToolURL is the official GitHub release artifact for a daily tool.
// The generator records it with its SHA256; hosts never compute it.
func PinnedToolURL(name, version, platform string) (string, error) {
	arch := map[string]map[string]string{
		"uv": {"linux/amd64": "x86_64", "linux/arm64": "aarch64"},
		"gh": {"linux/amd64": "amd64", "linux/arm64": "arm64"},
	}[name][platform]
	if arch == "" || strings.TrimSpace(version) == "" || strings.ContainsAny(version, "/?#") {
		return "", fmt.Errorf("no %s artifact for %s %s", name, version, platform)
	}
	switch name {
	case "uv":
		return "https://github.com/astral-sh/uv/releases/download/" + version + "/uv-" + arch + "-unknown-linux-gnu.tar.gz", nil
	default:
		return "https://github.com/cli/cli/releases/download/v" + version + "/gh_" + version + "_linux_" + arch + ".tar.gz", nil
	}
}
