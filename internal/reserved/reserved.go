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

var grok = map[string]bool{
	"auth": true, "grok_com_config": true, "endpoints": true, "mcp_servers": true,
	"plugins": true, "sandbox": true, "permission": true, "hooks": true,
	"skills": true, "skills.paths": true, "agent.definition": true,
	"shell_environment_policy": true, "cursor_worker": true,
	// Exact key: reserving all of ui would block ui.status_line.
	"ui.permission_mode": true,
}

func Grok(key string) bool {
	if grok[key] {
		return true
	}
	for k := range grok {
		if strings.HasPrefix(key, k+".") {
			return true
		}
	}
	return false
}

var agy = map[string]bool{
	"modelProvider": true, "agentMode": true, "toolPermission": true,
	"permissions": true, "permissionPreset": true, "permissionPresetLocked": true,
	"sandbox": true, "hooks": true, "mcp": true, "plugins": true,
	"customEndpoints": true, "gcp": true, "allowedDomains": true,
	"adcAuthMode": true, "authProviderType": true,
}

func Agy(key string) bool {
	if agy[key] {
		return true
	}
	for k := range agy {
		if strings.HasPrefix(key, k+".") {
			return true
		}
	}
	return false
}
