package container

import (
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"path"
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
// the mount is missing. uv, uvx and gh locations are checked as well; they
// count only when the host provides that tool (see ToolShadowWarnings).
const shadowScript = `for p in "$HOME/.local/share/claude/versions" "$HOME/.codex/packages" "$HOME/.grok/downloads"; do
  if [ -d "$p" ] && [ -n "$(ls -A "$p" 2>/dev/null)" ]; then printf '%s\n' "$p"; fi
done
for p in "$HOME/.local/bin/claude" "$HOME/.local/bin/codex" "$HOME/.local/bin/grok" /usr/local/lib/node_modules/@anthropic-ai/claude-code /usr/local/lib/node_modules/@openai/codex /usr/local/bin/claude /usr/local/bin/codex /usr/local/bin/grok \
  "$HOME/.local/bin/uv" "$HOME/.local/bin/uvx" "$HOME/.local/bin/gh" "$HOME/.cargo/bin/uv" "$HOME/.cargo/bin/uvx" /usr/local/bin/uv /usr/local/bin/uvx /usr/local/bin/gh /usr/bin/gh; do
  if [ -e "$p" ] || [ -L "$p" ]; then printf '%s\n' "$p"; fi
done`

// hostProvides reports whether the host has a tool the layer passes through.
var hostProvides = func(name string) bool { return tools.HostCLI(name) != "" }

// shadowTool maps a uv/uvx/gh hit to its tool; other hits return "".
func shadowTool(p string) string {
	switch path.Base(p) {
	case "uv", "uvx":
		return "uv"
	case "gh":
		return "gh"
	}
	return ""
}

// ToolShadowWarnings checks standard unmanaged installation destinations.
// Doctor reports them as errors; they never prevent a managed session. A
// container-installed uv or gh is expected while the host has none (agents
// install what they need) and becomes a shadow once the host provides it.
func ToolShadowWarnings(c Info) ([]string, error) {
	out, err := execOutput(c.ID, []string{"sh", "-c", shadowScript})
	if err != nil {
		return nil, err
	}
	return shadowWarnings(out, hostProvides), nil
}

func shadowWarnings(out string, provides func(string) bool) []string {
	var warnings []string
	for _, p := range strings.Split(strings.TrimSpace(out), "\n") {
		if p == "" {
			continue
		}
		if name := shadowTool(p); name != "" {
			if !provides(name) {
				continue
			}
			warnings = append(warnings, "shadow "+name+" installation at "+p+"; the host provides "+name+": remove the container installation")
			continue
		}
		warnings = append(warnings, "shadow CLI installation at "+p+"; remove the container installation and update the host CLI")
	}
	return warnings
}
