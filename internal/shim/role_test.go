package shim

import "testing"

func TestDetectRole(t *testing.T) {
	cases := []struct {
		argv []string
		want Role
	}{
		{[]string{"claude"}, RoleClaude},
		{[]string{"/Users/alice/.local/lib/agentbox/bin/codex"}, RoleCodex},
		{[]string{"grok"}, RoleGrok},
		{[]string{"/Users/alice/.local/lib/agentbox/bin/grok"}, RoleGrok},
		{[]string{"-grok"}, RoleGrok}, // login-shell leading dash
		{[]string{"agy"}, RoleAgy},
		{[]string{"/Users/alice/.local/lib/agentbox/bin/agy"}, RoleAgy},
		{[]string{"-agy"}, RoleAgy},       // login-shell leading dash
		{[]string{"-claude"}, RoleClaude}, // login-shell leading dash
		{[]string{"agentbox"}, RoleAgentbox},
		// Unknown argv[0] falls back to os.Executable(), then "agentbox".
		{[]string{"something-else"}, RoleAgentbox},
	}
	for _, c := range cases {
		if got := DetectRole(c.argv); got != c.want {
			t.Errorf("DetectRole(%v) = %q, want %q", c.argv, got, c.want)
		}
	}
}
