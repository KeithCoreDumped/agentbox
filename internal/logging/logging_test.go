package logging

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArgShape(t *testing.T) {
	cases := []struct {
		args []string
		want []string
	}{
		{nil, []string{}},
		{[]string{"--version"}, []string{"--version"}},
		// Prompt content must never be recorded.
		{[]string{"-p", "delete production db"}, []string{"-p", "<arg>"}},
		{[]string{"--print", "secret"}, []string{"--print", "<arg>"}},
		// Short options may carry attached secrets: -pPROMPT, -p=PROMPT.
		{[]string{"-psk-secret"}, []string{"-p<redacted>"}},
		{[]string{"-p=sk-secret"}, []string{"-p=<redacted>"}},
		{[]string{"-vh"}, []string{"-v<redacted>"}},
		{[]string{"-h"}, []string{"-h"}},
		// Whitelisted flag values are kept.
		{[]string{"--model", "opus"}, []string{"--model", "opus"}},
		{[]string{"--model=opus"}, []string{"--model=opus"}},
		{[]string{"--output-format", "stream-json"}, []string{"--output-format", "stream-json"}},
		// Non-whitelisted flag values are redacted.
		{[]string{"--api-key=sk-secret"}, []string{"--api-key=<redacted>"}},
		{[]string{"--setting-sources", "a,b"}, []string{"--setting-sources", "<arg>"}},
		// Positionals are masked; "--" ends flag parsing.
		{[]string{"file.go", "--", "--not-a-flag"}, []string{"<arg>", "--", "<arg>"}},
		{[]string{"--verbose", "prompt"}, []string{"--verbose", "<arg>"}},
	}
	for _, c := range cases {
		if got := ArgShape(c.args); strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("ArgShape(%v) = %v, want %v", c.args, got, c.want)
		}
	}
}

func TestAppendWritesLine(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e := Event{Event: "passthrough", CLI: "claude", Mode: "host", Reason: "no-match", Cwd: "/tmp"}
	if err := Append(e); err != nil {
		t.Fatal(err)
	}
	if err := Append(e); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "agentbox", "logs", "agentbox.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 log lines, got %d", len(lines))
	}
	var decoded Event
	if err := json.Unmarshal([]byte(lines[0]), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Time == "" || decoded.CLI != "claude" || decoded.ErrorCategory != nil {
		t.Errorf("bad record: %+v", decoded)
	}
}

func TestAppendBoundsLargeError(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	e := Event{Event: "reject", CLI: "claude", Reason: "config", ExecID: "abc", Error: strings.Repeat("x", 10000)}
	if err := Append(e); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "agentbox", "logs", "agentbox.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) >= maxLineBytes {
		t.Fatalf("record %d bytes", len(data))
	}
	var got Event
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.ExecID != "abc" || got.Error != "[truncated]" {
		t.Fatalf("record lost identity: %+v", got)
	}
}

func TestAppendAgyCredentialSource(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := Append(Event{Event: "session", CLI: "agy", Mode: "managed", Reason: "workspace-match", AgyCredentialSource: "oauth-keychain"}); err != nil {
		t.Fatal(err)
	}
	if err := Append(Event{Event: "session", CLI: "claude", Mode: "managed", Reason: "workspace-match"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "agentbox", "logs", "agentbox.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 log lines, got %d", len(lines))
	}
	if !strings.Contains(lines[0], `"agyCredentialSource":"oauth-keychain"`) {
		t.Errorf("first line missing agyCredentialSource: %s", lines[0])
	}
	if strings.Contains(lines[1], "agyCredentialSource") {
		t.Errorf("second line should omit empty agyCredentialSource: %s", lines[1])
	}
}
