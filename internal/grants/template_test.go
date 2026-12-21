package grants

import (
	"os"
	"strings"
	"testing"
)

// The template speaks of the container being changed, not of the
// internal recreate/rebuild/generation vocabulary.
func TestTemplateAvoidsInternalContainerWords(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		tmpl := strings.ToLower(Template("/ws", goos))
		for _, w := range []string{"recreate", "rebuild", "generation"} {
			if strings.Contains(tmpl, w) {
				t.Errorf("%s template mentions %q", goos, w)
			}
		}
		if !strings.Contains(tmpl, "takes effect on the next\n# session; no container change") {
			t.Errorf("%s template lacks the permission note", goos)
		}
	}
}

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

// The commented [[remote]] example is a valid grant once uncommented.
func TestTemplateRemoteExample(t *testing.T) {
	root := t.TempDir()
	tmpl := Template(root, "linux")
	start := strings.Index(tmpl, "# [[remote]]\n")
	if start < 0 {
		t.Fatal("template lacks the [[remote]] example")
	}
	block, _, _ := strings.Cut(tmpl[start:], "\n\n")
	var body strings.Builder
	body.WriteString("workspace = \"" + root + "\"\n")
	for _, line := range strings.Split(block, "\n") {
		body.WriteString(strings.TrimPrefix(line, "# ") + "\n")
	}
	g, err := Parse([]byte(body.String()), root)
	if err != nil || len(g.Remote) != 1 {
		t.Fatalf("remote example: %#v, %v\n%s", g.Remote, err, body.String())
	}
}
