package agybridge

import (
	"strings"
	"testing"
)

func TestStatusLine(t *testing.T) {
	const home = "/home/alice"
	const script = home + "/.agy-powerline/statusline.js"
	for _, tc := range []struct {
		name, command, want string
		ready, dropped      bool
	}{
		{name: "installer", command: "'/host/bin/node' '" + script + "'", want: "node '" + script + "'", ready: true},
		{name: "unquoted", command: "/host/bin/node " + script, want: "node '" + script + "'", ready: true},
		{name: "quoted arguments", command: "node " + script + ` "two words" "" "O'Reilly" ';' '$HOME'`, want: "node '" + script + `' 'two words' '' 'O'"'"'Reilly' ';' '$HOME'`, ready: true},
		{name: "wrong executable", command: "/host/bin/nodejs " + script, dropped: true},
		{name: "outside home", command: "/host/bin/node /other/.agy-powerline/statusline.js", dropped: true},
		{name: "home expansion", command: "/host/bin/node ~/" + ".agy-powerline/statusline.js", dropped: true},
		{name: "environment expansion", command: `/host/bin/node "$HOME/.agy-powerline/statusline.js"`, dropped: true},
		{name: "shell operator", command: "/host/bin/node " + script + " | hostname", dropped: true},
		{name: "escape", command: "/host/bin/node " + script + ` foo\ bar`, dropped: true},
		{name: "newline separator", command: "/host/bin/node " + script + "\nhostname", dropped: true},
		{name: "quoted newline", command: "node " + script + " 'a\nb'", want: "node '" + script + "' 'a\nb'", ready: true},
		{name: "unclosed", command: "'/host/bin/node " + script, dropped: true},
		{name: "missing snapshot", command: "/host/bin/node " + script, dropped: true},
		{name: "bare command", command: "hostname -s", want: "hostname -s"},
		{name: "bare node fallback", command: "node /other/script.js", want: "node /other/script.js"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := map[string]any{"type": "command", "command": tc.command, "stack_with_default": true}
			settings := map[string]any{"statusLine": line}
			_, warning := PlanStatusLine(settings, home).Apply(settings, tc.ready)
			if tc.dropped {
				if _, exists := settings["statusLine"]; exists || !strings.Contains(warning, "statusLine") || strings.Contains(warning, tc.command) {
					t.Fatalf("settings = %v, warning = %q", settings, warning)
				}
				return
			}
			if warning != "" || line["command"] != tc.want || line["type"] != "command" || line["stack_with_default"] != true {
				t.Fatalf("settings = %v, warning = %q", settings, warning)
			}
		})
	}
}

func TestStatusLineUnrecognizedShapes(t *testing.T) {
	for _, value := range []any{nil, "hostname", map[string]any{"type": "builtin"}, map[string]any{"command": 42}} {
		settings := map[string]any{"statusLine": value}
		if desc, warn := PlanStatusLine(settings, "/home/alice").Apply(settings, false); desc != "statusLine will be projected unchanged" || warn != "" {
			t.Fatalf("statusLine %v: %q, %q", value, desc, warn)
		}
	}
}
