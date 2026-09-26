// Package reserved defines agent configuration keys that cannot be forwarded.
package reserved

import "strings"

var claude = map[string]bool{
	"env": true, "hooks": true, "disableAllHooks": true, "allowManagedHooksOnly": true,
	"allowedHttpHookUrls": true, "httpHookAllowedEnvVars": true, "permissions": true,
	"apiKeyHelper": true, "awsAuthRefresh": true, "awsCredentialExport": true,
	"otelHeadersHelper": true,
}

func Claude(key string) bool { return claude[key] }

var codex = map[string]bool{
	"model_provider": true, "model_providers": true, "profile": true, "profiles": true,
	"shell_environment_policy": true, "approval_policy": true, "approvals_reviewer": true,
	"sandbox_mode": true, "sandbox_workspace_write": true, "mcp_servers": true, "projects": true,
}

func Codex(key string) bool {
	if codex[key] {
		return true
	}
	for _, p := range []string{"model_providers.", "profiles.", "shell_environment_policy.", "sandbox_workspace_write.", "mcp_servers.", "projects."} {
		if strings.HasPrefix(key, p) {
			return true
		}
	}
	return false
}
