package grants

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sshDoc(root, body string) []byte {
	return []byte("workspace = \"" + root + "\"\n" + body)
}

func TestParseSSH(t *testing.T) {
	root := t.TempDir()
	g, err := Parse(sshDoc(root, `
[[ssh]]
name = "gpu"
host = "gpu-host"
workspace = "a1b2c3"

[[ssh]]
name = "cpu2.lab"
host = "alice@10.0.0.2"
workspace = "/home/alice/src/proj"
agentbox = "~/.local/bin/agentbox"
`), root)
	if err != nil {
		t.Fatal(err)
	}
	want := []SSHGrant{
		{Name: "gpu", Host: "gpu-host", Workspace: "a1b2c3"},
		{Name: "cpu2.lab", Host: "alice@10.0.0.2", Workspace: "/home/alice/src/proj", Agentbox: "~/.local/bin/agentbox"},
	}
	if len(g.SSH) != 2 || g.SSH[0] != want[0] || g.SSH[1] != want[1] {
		t.Fatalf("SSH = %#v", g.SSH)
	}
	if !g.Empty() {
		t.Fatal("[[ssh]] made the grant non-empty")
	}
	if e, ok := FindSSH(g.SSH, "cpu2.lab"); !ok || e.Host != "alice@10.0.0.2" {
		t.Fatalf("FindSSH: %v %v", e, ok)
	}
	if _, ok := FindSSH(g.SSH, "nope"); ok {
		t.Fatal("FindSSH found a missing name")
	}
}

func TestParseSSHRejects(t *testing.T) {
	root := t.TempDir()
	entry := func(name, host, ws, ab string) string {
		s := "[[ssh]]\nname = " + quoteTOML(name) + "\nhost = " + quoteTOML(host) + "\nworkspace = " + quoteTOML(ws) + "\n"
		if ab != "" {
			s += "agentbox = " + quoteTOML(ab) + "\n"
		}
		return s
	}
	cases := map[string]struct{ body, want string }{
		"empty name":          {entry("", "h", "w", ""), "name must be"},
		"upper name":          {entry("GPU", "h", "w", ""), "name must be"},
		"leading dash name":   {entry("-gpu", "h", "w", ""), "name must be"},
		"name too long":       {entry(strings.Repeat("a", 64), "h", "w", ""), "name must be"},
		"name with slash":     {entry("a/b", "h", "w", ""), "name must be"},
		"duplicate":           {entry("gpu", "h", "w", "") + entry("gpu", "h2", "w", ""), "more than once"},
		"empty host":          {entry("gpu", "", "w", ""), "host is empty"},
		"dash host":           {entry("gpu", "-oProxyCommand=touch /tmp/x", "w", ""), "must not start with '-'"},
		"space host":          {entry("gpu", "a b", "w", ""), "whitespace"},
		"newline host":        {entry("gpu", "a\nb", "w", ""), "whitespace"},
		"tab host":            {entry("gpu", "a\tb", "w", ""), "whitespace"},
		"empty workspace":     {entry("gpu", "h", "", ""), "workspace is empty"},
		"quote workspace":     {entry("gpu", "h", "a'b", ""), "workspace may only"},
		"subst workspace":     {entry("gpu", "h", "$(id)", ""), "workspace may only"},
		"backtick workspace":  {entry("gpu", "h", "`id`", ""), "workspace may only"},
		"semicolon workspace": {entry("gpu", "h", "a;rm", ""), "workspace may only"},
		"space workspace":     {entry("gpu", "h", "/a b", ""), "workspace may only"},
		"dash workspace":      {entry("gpu", "h", "-x", ""), "workspace must not start"},
		"relative agentbox":   {entry("gpu", "h", "w", "bin/agentbox"), "absolute path or start with ~/"},
		"tilde user agentbox": {entry("gpu", "h", "w", "~bob/agentbox"), "absolute path or start with ~/"},
		"dollar agentbox":     {entry("gpu", "h", "w", "/opt/$X/agentbox"), "agentbox may only"},
		"dash agentbox":       {entry("gpu", "h", "w", "-x"), "agentbox must not start"},
		"unknown key":         {entry("gpu", "h", "w", "") + "user = \"bob\"\n", "unknown grant key ssh.user"},
	}
	for name, c := range cases {
		_, err := Parse(sshDoc(root, c.body), root)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

func quoteTOML(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`)
	return `"` + r.Replace(s) + `"`
}

// [[ssh]] is runtime authorization: adding, changing or removing entries
// never changes the digest, so it never makes a container stale.
func TestSSHNotInDigest(t *testing.T) {
	root := t.TempDir()
	base, err := Parse(sshDoc(root, ""), root)
	if err != nil {
		t.Fatal(err)
	}
	with, err := Parse(sshDoc(root, "[[ssh]]\nname = \"gpu\"\nhost = \"h\"\nworkspace = \"a1b2c3\"\n"), root)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := Parse(sshDoc(root, "[[ssh]]\nname = \"gpu2\"\nhost = \"h2\"\nworkspace = \"/x\"\nagentbox = \"/opt/agentbox\"\n"), root)
	if err != nil {
		t.Fatal(err)
	}
	if Digest(base) != EmptyDigest() || Digest(with) != EmptyDigest() || Digest(changed) != EmptyDigest() {
		t.Fatal("[[ssh]] entries changed the digest")
	}
}

// LoadSSH skips resource checks, like LoadPermission, and reports a bad
// entry as a *FileError.
func TestLoadSSH(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if got, err := LoadSSH(testWorkspace, "default"); err != nil || len(got) != 0 {
		t.Fatalf("missing file: %v, %v", got, err)
	}
	path := FilePath(testWorkspace, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + testWorkspace + "\"\n[[mount]]\npath = \"/nonexistent/agentbox-gone\"\n[[ssh]]\nname = \"gpu\"\nhost = \"gpu-host\"\nworkspace = \"a1b2c3\"\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSSH(testWorkspace, "default")
	if err != nil || len(got) != 1 || got[0].Host != "gpu-host" {
		t.Fatalf("LoadSSH: %v, %v", got, err)
	}
	if err := os.WriteFile(path, []byte("workspace = \""+testWorkspace+"\"\n[[ssh]]\nname = \"gpu\"\nhost = \"-x\"\nworkspace = \"a\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var fe *FileError
	if _, err := LoadSSH(testWorkspace, "default"); !errors.As(err, &fe) {
		t.Fatalf("bad host: %v", err)
	}
}
