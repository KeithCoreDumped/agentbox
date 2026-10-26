package container

import (
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"path/filepath"
	"strings"
)

// toolUpdateDirs are HOME-relative CLI self-update targets covered by
// read-only empty mounts.
var toolUpdateDirs = []string{".local/share/claude", ".codex/packages", ".grok/downloads"}

func ensureToolMountSources() error { return tools.EnsureRoots() }
func toolMounts(home string) []LiveMount {
	out := []LiveMount{{Type: "bind", Source: paths.ToolsDir(), Destination: tools.GuestRoot, Mode: "ro"}}
	for _, sub := range toolUpdateDirs {
		out = append(out, LiveMount{Type: "bind", Source: paths.EmptyDir(), Destination: filepath.Join(home, sub), Mode: "ro"})
	}
	return out
}

// ToolMountWarnings reports a missing or changed tool/update mount.
func ToolMountWarnings(c Info) []string {
	var out []string
	for _, m := range toolMounts(homeEnv(c)) {
		found := false
		for _, have := range c.LiveMounts() {
			if have.Destination == m.Destination && have.Source == m.Source && strings.Contains(have.Mode, "ro") {
				found = true
				break
			}
		}
		if !found {
			out = append(out, fmt.Sprintf("%s tool/update mount is absent or differs; rebuild this container", m.Destination))
		}
	}
	return out
}
func homeEnv(c Info) string {
	for _, e := range c.Env {
		if v, ok := strings.CutPrefix(e, "HOME="); ok {
			return v
		}
	}
	return ""
}

// shadowScript lists unmanaged CLI installations: updater targets in the HOME
// volume (non-empty directories) and entrypoints or npm packages elsewhere.
// The read-only updater mounts hide older HOME contents, so a hit there means
// the mount is missing.
const shadowScript = `for p in "$HOME/.local/share/claude/versions" "$HOME/.codex/packages" "$HOME/.grok/downloads"; do
  if [ -d "$p" ] && [ -n "$(ls -A "$p" 2>/dev/null)" ]; then printf '%s\n' "$p"; fi
done
for p in "$HOME/.local/bin/claude" "$HOME/.local/bin/codex" "$HOME/.local/bin/grok" /usr/local/lib/node_modules/@anthropic-ai/claude-code /usr/local/lib/node_modules/@openai/codex /usr/local/bin/claude /usr/local/bin/codex /usr/local/bin/grok; do
  if [ -e "$p" ] || [ -L "$p" ]; then printf '%s\n' "$p"; fi
done`

// ToolShadowWarnings checks standard unmanaged installation destinations.
// Doctor reports them as errors; they never prevent a managed session.
func ToolShadowWarnings(c Info) ([]string, error) {
	out, err := execOutput(c.ID, []string{"sh", "-c", shadowScript})
	if err != nil {
		return nil, err
	}
	var warnings []string
	for _, p := range strings.Split(strings.TrimSpace(out), "\n") {
		if p != "" {
			warnings = append(warnings, "shadow CLI installation at "+p+"; remove the container installation and update the host CLI")
		}
	}
	return warnings, nil
}
