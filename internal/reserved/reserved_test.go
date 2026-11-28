package reserved

import "testing"

func TestAgy(t *testing.T) {
	exact := []string{
		"modelProvider", "agentMode", "toolPermission",
		"permissions", "permissionPreset", "permissionPresetLocked",
		"sandbox", "hooks", "mcp", "plugins",
		"customEndpoints", "gcp", "allowedDomains",
		"adcAuthMode", "authProviderType",
	}
	for _, k := range exact {
		if !Agy(k) {
			t.Errorf("Agy(%q) = false, want true", k)
		}
		sub := k + ".sub"
		if !Agy(sub) {
			t.Errorf("Agy(%q) = false, want true", sub)
		}
		nested := k + ".a.b"
		if !Agy(nested) {
			t.Errorf("Agy(%q) = false, want true", nested)
		}
	}

	allowed := []string{
		"model",
		"theme",
		"sandboxed",
		"mcpServers",
		"modelProviderExtra",
	}
	for _, k := range allowed {
		if Agy(k) {
			t.Errorf("Agy(%q) = true, want false", k)
		}
	}
}
