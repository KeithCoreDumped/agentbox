package grants

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func remoteDoc(root, body string) []byte {
	return []byte("workspace = \"" + root + "\"\n" + body)
}

func TestParseRemote(t *testing.T) {
	root := t.TempDir()
	g, err := Parse(remoteDoc(root, `
[[remote]]
name = "gpu"
host = "gpu-host"
target = "a1b2c3d4e5f6"

[[remote]]
name = "cpu2.lab"
host = "alice@10.0.0.2:2222"
target = "~/src/proj"
agentbox = "~/.local/bin/agentbox"
password = "s3cret"

[[remote]]
name = "db"
target = "pg-dev"
user = "postgres:postgres"

[[remote]]
name = "shell"
host = "alice@10.0.0.2:2222"
password = "s3cret"
`), root)
	if err != nil {
		t.Fatal(err)
	}
	want := []RemoteGrant{
		{Name: "gpu", Host: "gpu-host", Target: "a1b2c3d4e5f6"},
		{Name: "cpu2.lab", Host: "alice@10.0.0.2:2222", Target: "~/src/proj", Agentbox: "~/.local/bin/agentbox", Password: "s3cret"},
		{Name: "db", Target: "pg-dev", User: "postgres:postgres"},
		{Name: "shell", Host: "alice@10.0.0.2:2222", Password: "s3cret"},
	}
	if len(g.Remote) != len(want) {
		t.Fatalf("Remote = %v", g.Remote)
	}
	for i := range want {
		if g.Remote[i] != want[i] {
			t.Errorf("entry %d = %v, want %v", i, g.Remote[i], want[i])
		}
	}
	routes := []string{RouteSSH, RouteSSH, RouteLocal, RouteHostShell}
	for i, r := range routes {
		if got := g.Remote[i].Route(); got != r {
			t.Errorf("entry %d route %s, want %s", i, got, r)
		}
	}
	if !g.Empty() {
		t.Fatal("[[remote]] made the grant non-empty")
	}
	if e, ok := FindRemote(g.Remote, "cpu2.lab"); !ok || e.Host != "alice@10.0.0.2:2222" {
		t.Fatalf("FindRemote: %v %v", e, ok)
	}
	if _, ok := FindRemote(g.Remote, "nope"); ok {
		t.Fatal("FindRemote found a missing name")
	}
}

// The password never shows through fmt verbs.
func TestRemoteGrantHidesPassword(t *testing.T) {
	g := RemoteGrant{Name: "x", Host: "h", Password: "hunter2-secret"}
	for _, s := range []string{fmt.Sprint(g), fmt.Sprintf("%v %+v %#v %s", g, g, g, g), fmt.Sprintf("%v", []RemoteGrant{g})} {
		if strings.Contains(s, "hunter2") {
			t.Fatalf("password leaked: %s", s)
		}
		if !strings.Contains(s, "<hidden>") {
			t.Fatalf("no placeholder: %s", s)
		}
	}
}

func TestRedactPasswords(t *testing.T) {
	in := "[[remote]]\nname = \"a\"\npassword = \"p\\\"w\"\n[[remote]]\npassword='lit'\n  password = \"\"\"multi\nline\"\"\"\nname = \"password\"\n"
	out := string(RedactPasswords([]byte(in)))
	for _, s := range []string{`p\"w`, "lit", "multi", "line\"\"\""} {
		if strings.Contains(out, s) {
			t.Fatalf("%q survived:\n%s", s, out)
		}
	}
	if strings.Count(out, `"<hidden>"`) != 3 || !strings.Contains(out, `name = "password"`) {
		t.Fatalf("unexpected redaction:\n%s", out)
	}
}

func TestParseRemoteRejects(t *testing.T) {
	root := t.TempDir()
	type e struct{ name, host, target, user, password, identity, agentbox string }
	entry := func(v e) string {
		s := "[[remote]]\nname = " + quoteTOML(v.name) + "\n"
		for _, kv := range [][2]string{{"host", v.host}, {"target", v.target}, {"user", v.user}, {"password", v.password}, {"identity", v.identity}, {"agentbox", v.agentbox}} {
			if kv[1] != "" {
				s += kv[0] + " = " + quoteTOML(kv[1]) + "\n"
			}
		}
		return s
	}
	cases := map[string]struct{ body, want string }{
		"empty name":          {entry(e{name: "", host: "h"}), "name must be"},
		"upper name":          {entry(e{name: "GPU", host: "h"}), "name must be"},
		"leading dash name":   {entry(e{name: "-gpu", host: "h"}), "name must be"},
		"name too long":       {entry(e{name: strings.Repeat("a", 64), host: "h"}), "name must be"},
		"name with slash":     {entry(e{name: "a/b", host: "h"}), "name must be"},
		"duplicate":           {entry(e{name: "gpu", host: "h"}) + entry(e{name: "gpu", host: "h2"}), "more than once"},
		"neither":             {entry(e{name: "gpu"}), `host = "localhost"`},
		"dash host":           {entry(e{name: "gpu", host: "-oProxyCommand=touch /tmp/x"}), "must not start with '-'"},
		"space host":          {entry(e{name: "gpu", host: "a b"}), "whitespace"},
		"newline host":        {entry(e{name: "gpu", host: "a\nb"}), "whitespace"},
		"bad port":            {entry(e{name: "gpu", host: "h:99999"}), "invalid port"},
		"empty user host":     {entry(e{name: "gpu", host: "@h"}), "invalid user"},
		"quote target":        {entry(e{name: "gpu", host: "h", target: "a'b"}), "target must be"},
		"subst target":        {entry(e{name: "gpu", host: "h", target: "$(id)"}), "target must be"},
		"backtick target":     {entry(e{name: "gpu", host: "h", target: "`id`"}), "target must be"},
		"semicolon path":      {entry(e{name: "gpu", host: "h", target: "/a;rm"}), "target path may only"},
		"space path":          {entry(e{name: "gpu", host: "h", target: "/a b"}), "target path may only"},
		"dash target":         {entry(e{name: "gpu", host: "h", target: "-x"}), "target must be"},
		"tilde user target":   {entry(e{name: "gpu", host: "h", target: "~bob/x"}), "must be absolute or start with ~/"},
		"long container":      {entry(e{name: "gpu", target: strings.Repeat("a", 129)}), "target must be"},
		"user without target": {entry(e{name: "gpu", host: "h", user: "bob"}), "user applies to container targets"},
		"bad user":            {entry(e{name: "gpu", target: "c", user: "bob;x"}), "user must be"},
		"dash user":           {entry(e{name: "gpu", target: "c", user: "-u"}), "user must be"},
		"password local":      {entry(e{name: "gpu", target: "c", password: "x"}), "need host"},
		"identity local":      {entry(e{name: "gpu", target: "c", identity: "/k"}), "need host"},
		"both auth":           {entry(e{name: "gpu", host: "h", password: "x", identity: "/k"}), "mutually exclusive"},
		"newline password":    {entry(e{name: "gpu", host: "h", password: "a\nb"}), "line breaks"},
		"relative identity":   {entry(e{name: "gpu", host: "h", identity: "id_rsa"}), "absolute path"},
		"odd identity":        {entry(e{name: "gpu", host: "h", identity: "/k$x"}), "identity may only"},
		"auth mismatch":       {entry(e{name: "a", host: "u@H:22", password: "x"}) + entry(e{name: "b", host: "u@h:22", target: "c"}), "same password or identity"},
		"agentbox local":      {entry(e{name: "gpu", target: "c", agentbox: "/opt/agentbox"}), "agentbox applies only"},
		"agentbox host shell": {entry(e{name: "gpu", host: "h", agentbox: "/opt/agentbox"}), "agentbox applies only"},
		"relative agentbox":   {entry(e{name: "gpu", host: "h", target: "w", agentbox: "bin/agentbox"}), "absolute path or start with ~/"},
		"dollar agentbox":     {entry(e{name: "gpu", host: "h", target: "w", agentbox: "/opt/$X/agentbox"}), "agentbox may only"},
		"dash agentbox":       {entry(e{name: "gpu", host: "h", target: "w", agentbox: "-x"}), "agentbox must not start"},
		"unknown key":         {entry(e{name: "gpu", host: "h"}) + "port = 22\n", "unknown grant key remote.port"},
		"old ssh table":       {"[[ssh]]\nname = \"gpu\"\nhost = \"h\"\nworkspace = \"w\"\n", "[[ssh]] was renamed to [[remote]]"},
	}
	for name, c := range cases {
		_, err := Parse(remoteDoc(root, c.body), root)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "hunter") {
			t.Errorf("%s: error shows a password", name)
		}
	}
}

// The same host may appear in several entries with equal authentication.
func TestParseRemoteSameHostSameAuth(t *testing.T) {
	root := t.TempDir()
	body := "[[remote]]\nname = \"a\"\nhost = \"h\"\nidentity = \"~/.ssh/k\"\n[[remote]]\nname = \"b\"\nhost = \"h\"\ntarget = \"c\"\nidentity = \"~/.ssh/k\"\n[[remote]]\nname = \"c\"\nhost = \"other\"\n"
	if _, err := Parse(remoteDoc(root, body), root); err != nil {
		t.Fatal(err)
	}
}

func TestValidTarget(t *testing.T) {
	for _, ok := range []string{"/srv/ws", "~/src/p", "a1b2c3d4e5f6", "pg-dev", "my_db.1", strings.Repeat("f", 64)} {
		if err := ValidTarget(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "~", "~x", "-c", ".x", "a b", "a/b", "x$y", "/a b"} {
		if ValidTarget(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCheckRemoteFiles(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "k")
	if err := os.WriteFile(key, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries := []RemoteGrant{{Name: "a", Host: "h", Identity: key}}
	if err := CheckRemoteFiles(entries); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("wide key: %v", err)
	}
	os.Chmod(key, 0o600)
	if err := CheckRemoteFiles(entries); err != nil {
		t.Fatal(err)
	}
	entries[0].Identity = filepath.Join(dir, "missing")
	if err := CheckRemoteFiles(entries); err == nil {
		t.Fatal("missing key accepted")
	}
}

func quoteTOML(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`)
	return `"` + r.Replace(s) + `"`
}

// [[remote]] is runtime authorization: adding, changing or removing
// entries never changes the digest, so it never makes a container stale.
func TestRemoteNotInDigest(t *testing.T) {
	root := t.TempDir()
	base, err := Parse(remoteDoc(root, ""), root)
	if err != nil {
		t.Fatal(err)
	}
	with, err := Parse(remoteDoc(root, "[[remote]]\nname = \"gpu\"\nhost = \"h\"\ntarget = \"a1b2c3\"\n"), root)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := Parse(remoteDoc(root, "[[remote]]\nname = \"gpu2\"\nhost = \"h2\"\ntarget = \"/x\"\nagentbox = \"/opt/agentbox\"\npassword = \"p\"\n"), root)
	if err != nil {
		t.Fatal(err)
	}
	if Digest(base) != EmptyDigest() || Digest(with) != EmptyDigest() || Digest(changed) != EmptyDigest() {
		t.Fatal("[[remote]] entries changed the digest")
	}
}

// LoadRemote skips resource checks, like LoadPermission, and reports a
// bad entry as a *FileError.
func TestLoadRemote(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if got, err := LoadRemote(testWorkspace, "default"); err != nil || len(got) != 0 {
		t.Fatalf("missing file: %v, %v", got, err)
	}
	path := FilePath(testWorkspace, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + testWorkspace + "\"\n[[mount]]\npath = \"/nonexistent/agentbox-gone\"\n[[remote]]\nname = \"gpu\"\nhost = \"gpu-host\"\ntarget = \"a1b2c3\"\nidentity = \"/nonexistent/key\"\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadRemote(testWorkspace, "default")
	if err != nil || len(got) != 1 || got[0].Host != "gpu-host" {
		t.Fatalf("LoadRemote: %v, %v", got, err)
	}
	if err := os.WriteFile(path, []byte("workspace = \""+testWorkspace+"\"\n[[remote]]\nname = \"gpu\"\nhost = \"-x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var fe *FileError
	if _, err := LoadRemote(testWorkspace, "default"); !errors.As(err, &fe) {
		t.Fatalf("bad host: %v", err)
	}
	if err := os.WriteFile(path, []byte("workspace = \""+testWorkspace+"\"\n[[ssh]]\nname = \"gpu\"\nhost = \"h\"\nworkspace = \"w\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRemote(testWorkspace, "default"); !errors.As(err, &fe) || !errors.Is(err, ErrSSHRenamed) {
		t.Fatalf("old table: %v", err)
	}
}
