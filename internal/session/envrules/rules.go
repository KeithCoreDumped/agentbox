// Package envrules collects the common and CLI-specific session environment rules.
package envrules

import (
	agy "github.com/KeithCoreDumped/agentbox/internal/agybridge/envrules"
	claude "github.com/KeithCoreDumped/agentbox/internal/claudebridge/envrules"
	codex "github.com/KeithCoreDumped/agentbox/internal/codexbridge/envrules"
	grok "github.com/KeithCoreDumped/agentbox/internal/grokbridge/envrules"
)

func BuiltIn() (allow, deny []string) {
	allow = []string{
		"NO_COLOR", "TERM", "LANG", "LC_ALL", "AIONUI_*",
		"http_proxy", "https_proxy", "no_proxy", "all_proxy",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
	}
	deny = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "NODE_OPTIONS", "AGENTBOX_*"}
	for _, rules := range []func() ([]string, []string){claude.Rules, codex.Rules, grok.Rules, agy.Rules} {
		a, d := rules()
		allow = append(allow, a...)
		deny = append(deny, d...)
	}
	return allow, deny
}
