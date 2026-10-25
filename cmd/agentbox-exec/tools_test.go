//go:build darwin || linux

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHintMessageReadsCLICaches(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".codex"), 0o700)
	os.MkdirAll(filepath.Join(home, ".grok"), 0o700)
	os.WriteFile(filepath.Join(home, ".codex", "version.json"), []byte(`{"latest_version":"0.170.0"}`), 0o600)
	os.WriteFile(filepath.Join(home, ".grok", "version.json"), []byte(`{"version":"1.0.41","stable_version":"1.0.41","checked_at":"2026-10-25T00:00:00Z"}`), 0o600)
	for _, tc := range []struct{ argv0, want string }{
		{"/opt/agentbox/tools/codex/0.163.0-0123456789abcdef0123/bin/codex", "codex 0.170.0 available (host 0.163.0); update the host CLI"},
		{"/opt/agentbox/tools/codex/0.163.0-alpha.2-0123456789abcdef0123/bin/codex", "codex 0.170.0 available (host 0.163.0-alpha.2); update the host CLI"},
		{"/opt/agentbox/tools/codex/0.171.0-0123456789abcdef0123/bin/codex", ""},
		{"/opt/agentbox/tools/grok/1.0.40-0123456789abcdef0123/bin/grok", "grok 1.0.41 available (host 1.0.40); update the host CLI"},
		{"/opt/agentbox/tools/grok/1.0.41-0123456789abcdef0123/bin/grok", ""},
		{"/opt/agentbox/tools/claude/1.0.0-0123456789abcdef0123/bin/claude", ""},
		{"/usr/bin/codex", ""},
	} {
		if got := hintMessage([]string{tc.argv0}, home); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.argv0, got, tc.want)
		}
	}
}
