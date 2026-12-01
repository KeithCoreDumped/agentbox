// Package envrules declares host environment rules for the claude integration.
package envrules

func Rules() (allow, deny []string) {
	return []string{"ANTHROPIC_*", "CLAUDE_*"}, []string{"CLAUDE_CONFIG_DIR"}
}
