package grants

import (
	"os"
	"strings"
	"testing"
)

func TestTemplateAndUnknownKey(t *testing.T) {
	root := t.TempDir()
	g, err := Parse([]byte(Template(root, "linux")), root)
	if err != nil || !g.Empty() || Digest(g) != EmptyDigest() || g.Permission != "" {
		t.Fatalf("template: %#v, %v", g, err)
	}
	if !strings.Contains(Template(root, "linux"), "# permission = \"full\"") {
		t.Fatal("template lacks the commented permission example")
	}
	_, err = Parse([]byte("workspace = \""+root+"\"\n[[mounts]]\npath = \"/tmp\"\n"), root)
	if err == nil || !strings.Contains(err.Error(), "unknown grant key") {
		t.Fatalf("unknown key accepted: %v", err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, created, err := Init(root, "default")
	if err != nil || !created {
		t.Fatalf("init: %v, %v", created, err)
	}
	if err := os.WriteFile(path, []byte("user edits"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, created, err = Init(root, "default")
	if err != nil || created {
		t.Fatalf("re-init: %v, %v", created, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "user edits" {
		t.Fatalf("overwritten: %q, %v", data, err)
	}
}
