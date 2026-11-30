package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

func TestLogsFilterAndDetail(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, e := range []logging.Event{
		{Event: "passthrough", CLI: "claude", Mode: "host", Reason: "no-match", ExecID: "first", Workspace: "/a"},
		{Event: "reject", CLI: "claude", Mode: "managed", Reason: "workspace-match", ExecID: "second", Workspace: "/b", Error: "invalid config", ErrorCategory: stringPtr("config")},
	} {
		if err := logging.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	var out, errb bytes.Buffer
	if code := cmdLogs([]string{"second", "--json"}, &out, &errb); code != 0 || !strings.Contains(out.String(), `"execId":"second"`) || strings.Contains(out.String(), `"execId":"first"`) {
		t.Fatalf("filtered JSON: %d %s %s", code, out.String(), errb.String())
	}
	out.Reset()
	if code := cmdLogs([]string{"--last", "--errors"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "run `agentbox config check`") {
		t.Fatalf("detail: %d %s %s", code, out.String(), errb.String())
	}
}

func stringPtr(s string) *string { return &s }

func TestLogsReadRotatedFiles(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := logging.Append(logging.Event{Event: "passthrough", ExecID: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(paths.LogFile(), paths.LogFile()+".1"); err != nil {
		t.Fatal(err)
	}
	if err := logging.Append(logging.Event{Event: "reject", ExecID: "new"}); err != nil {
		t.Fatal(err)
	}
	lines, err := readLogs()
	if err != nil || len(lines) != 2 || lines[0].event.ExecID != "old" || lines[1].event.ExecID != "new" {
		t.Fatalf("rotated logs: %#v (%v)", lines, err)
	}
}

func TestLogAdviceConfigSources(t *testing.T) {
	cat := "config"
	for _, tc := range []struct{ message, want string }{
		{"workspace grant: /tmp/workspaces/project.toml: unknown key mounts", "agentbox grant check"},
		{"/tmp/codex/config.toml selects a profile; profile-based provider switching is not supported", "agentbox doctor"},
		{"cannot parse /home/alice/.grok/config.toml:1:1 as TOML", "agentbox doctor"},
		{"cannot load agy OAuth credential (oauth-keychain (gemini/antigravity): oauth credential not found); sign in on the host with `agy` or set GEMINI_API_KEY", "GEMINI_API_KEY"},
		{`agy OAuth credential from oauth-keychain (gemini/antigravity) is invalid: unsupported agy OAuth account type in field "auth_method"`, "personal consumer account"},
		{"cannot load agy OAuth credential (oauth-secret-service (gemini/antigravity): secret-tool not found)", "libsecret-tools"},
		{"cannot parse /home/alice/.gemini/antigravity-cli/settings.json:1:5 as JSON", "host Agy settings.json"},
		{"GEMINI_API_KEY is withheld by the credential gateway; agy API key mode cannot start", "[proxy.gateway]"},
		{"/tmp/agentbox/config.toml:2: unknown key image.tagg", "agentbox config check"},
		{"proxy registration limit reached: at most 8 distinct proxy targets per container; run agentbox stop and retry", "agentbox stop"},
	} {
		got := logAdvice(logging.Event{ErrorCategory: &cat, Error: tc.message})
		if !strings.Contains(got, tc.want) {
			t.Errorf("%q: got %q, want %q", tc.message, got, tc.want)
		}
	}
	for _, tc := range []struct{ cli, message, want string }{
		{"claude", "statusLine command names a host path that cannot run inside the container; statusLine is not projected", "Claude settings"},
		{"grok", "ui.status_line command names a host path that cannot run inside the container; ui.status_line is not projected", "Grok config"},
		{"agy", "statusLine dropped: agy-powerline script unavailable for delivery", "Agy statusLine"},
	} {
		got := logAdvice(logging.Event{CLI: tc.cli, Notices: []logging.Notice{{Code: "statusline-dropped", Message: tc.message}}})
		if !strings.Contains(got, tc.want) {
			t.Errorf("statusline-dropped %q: got %q", tc.message, got)
		}
	}
	for _, tc := range []struct{ code, want string }{
		{"aux-protocol", "agentbox upgrade"},
		{"grant-error", "agentbox grant check"},
		{"stale-grant", "agentbox grant apply"},
		{"dropped-proxy", "proxy"},
		{"grok-key-unsupported", "Grok config"},
		{"grok-overlay-dropped", "Grok config"},
		{"grok-arg-unsupported", "outside the managed workspace"},
		{"agy-settings-skipped", "--settings"},
		{"agy-arg-unsupported", "outside the managed workspace"},
		{"aux-file-skipped", "[[session.files]]"},
	} {
		got := logAdvice(logging.Event{Notices: []logging.Notice{{Code: tc.code}}})
		if !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %q", tc.code, got)
		}
	}
}
