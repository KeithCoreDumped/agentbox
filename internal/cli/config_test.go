package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigShowArraySourceAndRequiredFile(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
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
