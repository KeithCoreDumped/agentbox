package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestConfigShowArraySourceAndRequiredFile(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[[session.files]]\nhost = \"/tmp/absent-agentbox-test\"\nguest = \"required.json\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := cmdConfig([]string{"show"}, &out, &errb); code != 0 {
		t.Fatalf("show: %d %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "host = \"/tmp/absent-agentbox-test\" # file") || !strings.Contains(out.String(), "optional = false # default") {
		t.Fatalf("array sources: %s", out.String())
	}
	out.Reset()
	errb.Reset()
	if code := cmdConfig([]string{"check"}, &out, &errb); code != 95 || !strings.Contains(errb.String(), "required auxiliary file") {
		t.Fatalf("required file: %d %s", code, errb.String())
	}
}

// config check validates the grant of every managed workspace without Docker:
// a mount start would reject and network = "proxy" without [proxy] both fail.
func TestConfigCheckReportsManagedGrantErrors(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	for _, tc := range []struct{ name, body, want string }{
		// Unlike /home (a symlink on macOS), / is canonical on both hosts.
		{"root mount", "[[mount]]\npath = \"/\"\n", "path is /"},
		{"proxy without config", "network = \"proxy\"\n", "network=proxy requires [proxy] configuration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := workspace.Canonicalize(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := workspace.Manage(root, workspace.DefaultProfile); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = workspace.Unmanage(root) })
			path := grants.FilePath(root, workspace.DefaultProfile)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("workspace = \""+root+"\"\n"+tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			var out, errb bytes.Buffer
			code := cmdConfig([]string{"check"}, &out, &errb)
			want := "workspace " + root + " (profile default): grant error: "
			if code != 95 || !strings.Contains(errb.String(), want) || !strings.Contains(errb.String(), tc.want) || strings.Contains(out.String(), "config valid") {
				t.Fatalf("check = %d stdout=%q stderr=%q", code, out.String(), errb.String())
			}
		})
	}
}

// With a valid [proxy] the platform check needs Docker; when Docker is
// unavailable it is a warning rather than an error.
func TestConfigCheckWarnsWhenProxyPlatformUnknown(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	cfgPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox", "config.toml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("[proxy]\nmode = \"host\"\n[proxy.host]\nupstream = \"http://127.0.0.1:7890\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := workspace.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(root, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	path := grants.FilePath(root, workspace.DefaultProfile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("workspace = \""+root+"\"\nnetwork = \"proxy\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := cmdConfig([]string{"check"}, &out, &errb)
	if code != 0 || !strings.Contains(errb.String(), "grant warning: cannot check proxy platform") || !strings.Contains(out.String(), "config valid") {
		t.Fatalf("check = %d stdout=%q stderr=%q", code, out.String(), errb.String())
	}
}
