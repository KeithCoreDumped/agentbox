package routing

import "testing"

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDecide(t *testing.T) {
	claudeWhitelist := []string{"update", "doctor", "login", "logout", "auth", "mcp", "config", "setup-token", "--help", "-h"}
	roots := []string{"/Users/alice/src/demo-app", "/Users/alice/src/demo-app/packages/web"}

	cases := []struct {
		name          string
		args          []string
		env           map[string]string
		cwd           string
		wantMode      Mode
		wantReason    Reason
		wantWorkspace string
	}{
		// Rule order: AGENTBOX_MANAGED beats everything.
		{"managed env guard", []string{"update"}, map[string]string{"AGENTBOX_MANAGED": "1", "AGENTBOX_MODE": "managed"}, "/Users/alice/src/demo-app", ModeHost, ReasonManagedEnvGuard, ""},
		// AGENTBOX_MODE override beats whitelist and workspace.
		{"mode host override", []string{"chat"}, map[string]string{"AGENTBOX_MODE": "host"}, "/Users/alice/src/demo-app", ModeHost, ReasonModeOverride, ""},
		{"mode managed override", []string{"update"}, map[string]string{"AGENTBOX_MODE": "managed"}, "/tmp", ModeManaged, ReasonModeOverride, ""},
		{"mode bogus ignored", []string{"update"}, map[string]string{"AGENTBOX_MODE": "bogus"}, "/tmp", ModeHost, ReasonHostCommand, ""},
		// Whitelist: first non-flag arg, or all-whitelisted flags.
		{"whitelist subcommand", []string{"update"}, nil, "/Users/alice/src/demo-app", ModeHost, ReasonHostCommand, ""},
		{"whitelist flag only", []string{"--help"}, nil, "/tmp", ModeHost, ReasonHostCommand, ""},
		{"whitelist flag plus arg", []string{"--help", "extra"}, nil, "/tmp", ModeHost, ReasonNoMatch, ""},
		{"nonwhitelist flag only", []string{"--verbose"}, nil, "/tmp", ModeHost, ReasonNoMatch, ""},
		{"empty argv not host command", nil, nil, "/tmp", ModeHost, ReasonNoMatch, ""},
		// Version probe: bare --version or -v only.
		{"version probe", []string{"--version"}, nil, "/Users/alice/src/demo-app", ModeHost, ReasonVersionProbe, ""},
		{"version probe short", []string{"-v"}, nil, "/tmp", ModeHost, ReasonVersionProbe, ""},
		{"version plus arg not probe", []string{"--version", "x"}, nil, "/tmp", ModeHost, ReasonNoMatch, ""},
		// Workspace match: cwd under root, longest wins, boundary-safe.
		{"workspace match root", []string{}, nil, "/Users/alice/src/demo-app", ModeManaged, ReasonWorkspaceMatch, "/Users/alice/src/demo-app"},
		{"workspace match nested longest", []string{"chat"}, nil, "/Users/alice/src/demo-app/packages/web/src", ModeManaged, ReasonWorkspaceMatch, "/Users/alice/src/demo-app/packages/web"},
		{"prefix but not boundary", []string{}, nil, "/Users/alice/src/demo-app2", ModeHost, ReasonNoMatch, ""},
		{"no match", []string{"chat"}, nil, "/Users/alice/elsewhere", ModeHost, ReasonNoMatch, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Decide("claude", c.args, envOf(c.env), c.cwd, claudeWhitelist, roots)
			if got.Mode != c.wantMode || got.Reason != c.wantReason || got.Workspace != c.wantWorkspace {
				t.Errorf("Decide = %+v, want mode=%v reason=%v workspace=%q",
					got, c.wantMode, c.wantReason, c.wantWorkspace)
			}
		})
	}
}
