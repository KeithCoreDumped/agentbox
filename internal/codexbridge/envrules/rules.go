// Package envrules declares host environment rules for the codex integration.
package envrules

func Rules() (allow, deny []string) {
	return []string{"CODEX_*"}, []string{"CODEX_HOME", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"}
}
