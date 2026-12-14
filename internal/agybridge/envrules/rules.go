// Package envrules declares host environment rules for the agy integration.
package envrules

func Rules() (allow, deny []string) {
	return []string{"GEMINI_API_KEY", "GOOGLE_GEMINI_BASE_URL", "AGY_CLI_*"}, []string{"AGY_CLI_FORCE_FILE_TOKEN_STORAGE", "AGY_UNIFIED_LOGIN", "AGY_CLI_DISABLE_AUTO_UPDATE", "AGY_ACCOUNT", "AGY_ADC_AUTH", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_GENAI_USE_VERTEXAI", "ANTIGRAVITY_*", "AGY_LLM_GATEWAY_*"}
}
