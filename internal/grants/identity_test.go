package grants

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestParseMAC(t *testing.T) {
	for in, want := range map[string]string{
		"00:11:22:33:44:55": "00:11:22:33:44:55",
		"02-AB-cd-EF-01-23": "02:ab:cd:ef:01:23",
		"A8:5E:45:00:00:01": "a8:5e:45:00:00:01", // globally administered
	} {
		got, err := ParseMAC(in)
		if err != nil || got != want {
			t.Errorf("ParseMAC(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for in, msg := range map[string]string{
		"01:00:5e:00:00:01":    "multicast",
		"ff:ff:ff:ff:ff:ff":    "multicast",
		"00:00:00:00:00:00":    "all zeros",
		"00:11:22:33:44":       "six two-digit",
		"00:11:22:33:44:55:66": "six two-digit",
		"0:11:22:33:44:55":     "six two-digit",
		"00:11-22:33:44:55":    "six two-digit",
		"0011.2233.4455":       "six two-digit",
		"00:11:22:33:44:gg":    "six two-digit",
		"":                     "six two-digit",
		"+0:11:22:33:44:55":    "six two-digit",
	} {
		if _, err := ParseMAC(in); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("ParseMAC(%q) error %v, want %q", in, err, msg)
		}
	}
}

func TestParseHostname(t *testing.T) {
	for in, want := range map[string]string{
		"lic-host":                      "lic-host",
		"LIC-Host":                      "lic-host",
		"node1.example.com":             "node1.example.com",
		"a":                             "a",
		strings.Repeat("a", 63):         strings.Repeat("a", 63),
		strings.Repeat("a.", 31) + "bc": strings.Repeat("a.", 31) + "bc",
	} {
		got, err := ParseHostname(in)
		if err != nil || got != want {
			t.Errorf("ParseHostname(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"",
		strings.Repeat("a", 64),        // label too long
		strings.Repeat("a.", 32) + "b", // 65 bytes
		"-host", "host-", "a..b", ".host", "host.",
		"host_name", "host name", "hôst",
	} {
		if _, err := ParseHostname(in); err == nil {
			t.Errorf("ParseHostname(%q) accepted", in)
		}
	}
}

func TestParseIdentityKeys(t *testing.T) {
	root := t.TempDir()
	g, err := Parse([]byte("workspace = \""+root+"\"\nmac_address = \"02-00-00-AA-BB-01\"\nhostname = \"Lic-Host.Example\"\n"), root)
	if err != nil {
		t.Fatal(err)
	}
	if g.MACAddress != "02:00:00:aa:bb:01" || g.Hostname != "lic-host.example" || g.Empty() {
		t.Fatalf("grant %+v", g)
	}
	for doc, msg := range map[string]string{
		"mac_address = 1\n":                            "mac_address must be a string",
		"hostname = true\n":                            "hostname must be a string",
		"mac_address = \"01:00:00:00:00:01\"\n":        "multicast",
		"hostname = \"bad_name\"\n":                    "may only contain",
		"[[mount]]\npath = \"/x\"\nhostname = \"h\"\n": "move hostname before all tables",
	} {
		_, err := Parse([]byte("workspace = \""+root+"\"\n"+doc), root)
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("%q: error %v, want %q", doc, err, msg)
		}
	}
}

func TestIdentityDigest(t *testing.T) {
	base := Grant{Network: "proxy", Mounts: []Mount{{Path: "/data", Mode: MountModeRO}}}
	if Digest(Grant{}) != EmptyDigest() {
		t.Fatal("empty digest changed")
	}
	withMAC := base
	withMAC.MACAddress = "02:00:00:00:00:01"
	if Digest(withMAC) != Digest(base) {
		t.Fatal("mac_address changed the digest")
	}
	withHost := base
	withHost.Hostname = "lic-host"
	other := base
	other.Hostname = "other-host"
	if Digest(withHost) == Digest(base) || Digest(withHost) == Digest(other) {
		t.Fatal("hostname set, changed or removed must change the digest")
	}
	// Grants without the new keys keep the digest of earlier versions.
	sum := sha256.Sum256([]byte("v1\nnetwork proxy\n"))
	if Digest(Grant{Network: "proxy", MACAddress: "02:00:00:00:00:01"}) != hex.EncodeToString(sum[:]) {
		t.Fatal("digest of a grant without hostname changed")
	}
}

func TestSnapshotRecordsIdentity(t *testing.T) {
	dir := t.TempDir()
	g := Grant{Hostname: "lic-host", MACAddress: "02:00:00:00:00:01"}
	if err := WriteSnapshot(dir, g); err != nil {
		t.Fatal(err)
	}
	s, err := ReadSnapshot(dir)
	if err != nil || s.Hostname != "lic-host" || s.MACAddress != "02:00:00:00:00:01" || s.Digest != Digest(g) {
		t.Fatalf("snapshot %+v, %v", s, err)
	}
	if err := RecordSnapshotMAC(dir, ""); err != nil {
		t.Fatal(err)
	}
	s, err = ReadSnapshot(dir)
	if err != nil || s.MACAddress != "" || s.Hostname != "lic-host" || s.Digest != Digest(g) {
		t.Fatalf("after record %+v, %v", s, err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, SnapshotName))
	if strings.Contains(string(data), "mac_address") {
		t.Fatalf("empty MAC written: %s", data)
	}
}

func TestDeclaredMACs(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	a, b, c, d := "/ws/a", "/ws/b", "/ws/c", "/ws/d"
	old := workspaceEntries
	workspaceEntries = func() (map[string]workspace.Entry, error) {
		return map[string]workspace.Entry{a: {Profile: "default"}, b: {Profile: "default"}, c: {Profile: "gpu"}, d: {}}, nil
	}
	t.Cleanup(func() { workspaceEntries = old })
	write := func(root, profile, body string) {
		path := FilePath(root, profile)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("workspace = \""+root+"\"\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(a, "default", "mac_address = \"02:00:00:00:00:01\"\n")
	write(b, "default", "mac_address = \"02-00-00-00-00-01\"\n")
	write(c, "gpu", "mac_address = \"02:00:00:00:00:02\"\n")
	write(d, "default", "mac_address = \"bad\"\n")
	got, err := DeclaredMACs()
	if err != nil || len(got) != 3 {
		t.Fatalf("declared %+v, %v", got, err)
	}
	dups := DuplicateMACs(got)
	if len(dups) != 1 || len(dups["02:00:00:00:00:01"]) != 2 {
		t.Fatalf("duplicates %+v", dups)
	}
}

func TestEffectiveHostname(t *testing.T) {
	if got := (Grant{}).EffectiveHostname("/src/My Proj", "default"); got != workspace.Hostname("/src/My Proj", "default") {
		t.Fatalf("derived %q", got)
	}
	if got := (Grant{Hostname: "lic"}).EffectiveHostname("/src/p", "default"); got != "lic" {
		t.Fatalf("override %q", got)
	}
}

func TestTemplateShowsIdentityKeys(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		tmpl := Template("/ws", goos)
		if !strings.Contains(tmpl, "# mac_address = ") || !strings.Contains(tmpl, "# hostname = ") {
			t.Errorf("%s template lacks identity examples", goos)
		}
		if strings.Index(tmpl, "# hostname = ") > strings.Index(tmpl, "# [[mount]]") {
			t.Errorf("%s template puts hostname after a table", goos)
		}
	}
}
