// Package envrules declares host environment rules for the grok integration.
package envrules

func Rules() (allow, deny []string) {
	return []string{"GROK_*", "XAI_*"}, []string{"GROK_HOME", "GROK_CONFIG", "GROK_CONFIG_PATH", "GROK_AUTH_PROVIDER_COMMAND", "GROK_LOG_FILE"}
}
