package pkgcfg

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/testutil"
)

func fakeCondaPrefix(t *testing.T, dir string) string {
	t.Helper()
	prefix := filepath.Join(dir, "miniforge3")
	exe := filepath.Join(prefix, "condabin", "conda")
	fixture(t, exe, "#!/bin/sh\nprintf '%s\\n' '{\"pkgs_dirs\":[]}'\n")
	if e := os.Chmod(exe, 0o700); e != nil {
		t.Fatal(e)
	}
	return prefix
}

func TestRefreshWritesCondaLinkAndConfig(t *testing.T) {
	home := testutil.CanonicalTempDir(t)
	run := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(home, "xdg"))
	t.Setenv("PIP_CONFIG_FILE", os.DevNull)
	prefix := fakeCondaPrefix(t, home)
	link := filepath.Join(run, "tools", "bin", "conda")
	if e := os.MkdirAll(filepath.Dir(link), 0o700); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink("/stale/condabin/conda", link); e != nil {
		t.Fatal(e)
	}
	fixture(t, filepath.Join(home, ".condarc"), "channels: [conda-forge]\n")
	info := &CondaInfo{Prefix: prefix}
	r, e := Refresh(run, Options{Home: home, GOOS: "linux", Conda: info})
	if e != nil || r.Conda != info {
		t.Fatalf("%#v %v", r, e)
	}
	if target, e := os.Readlink(link); e != nil || target != filepath.Join(prefix, "condabin", "conda") {
		t.Fatalf("%s %v", target, e)
	}
	b, e := os.ReadFile(filepath.Join(run, "config", "condarc"))
	if e != nil || !bytes.Contains(b, []byte("conda-forge")) || !bytes.Contains(b, []byte("conda-pkgs")) {
		t.Fatalf("%s %v", b, e)
	}
	entries, _ := os.ReadDir(filepath.Dir(link))
	if len(entries) != 1 {
		t.Fatalf("temporary link left behind: %v", entries)
	}
	if _, e = Refresh(run, Options{Home: home, GOOS: "linux"}); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{link, filepath.Join(run, "config", "condarc")} {
		if _, e := os.Lstat(p); !os.IsNotExist(e) {
			t.Fatalf("%s kept without conda grant", p)
		}
	}
}

func TestCondarcEmptyDocumentsAndHostKeys(t *testing.T) {
	home := t.TempDir()
	info := &CondaInfo{Prefix: "/opt/conda"}
	for _, doc := range []string{"---\n", "null\n", "~\n", ""} {
		fixture(t, filepath.Join(home, ".condarc"), doc)
		b, e := condarc(home, info, &Report{})
		if e != nil || !bytes.Contains(b, []byte("conda-pkgs")) {
			t.Fatalf("%q: %s %v", doc, b, e)
		}
	}
	fixture(t, filepath.Join(home, ".condarc"), `proxy_servers:
  https: http://proxy.example:3128
ssl_verify: /etc/ssl/corp.pem
channels:
  - conda-forge
  - file:///srv/channel
  - /srv/other
default_channels:
  - https://repo.example/main
  - ~/local
custom_channels:
  mine: /srv/custom
  remote: https://custom.example
`)
	r := Report{}
	b, e := condarc(home, info, &r)
	if e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{"proxy", "corp.pem", "/srv", "~/local", "mine"} {
		if bytes.Contains(b, []byte(s)) {
			t.Fatalf("host key %q kept: %s", s, b)
		}
	}
	for _, s := range []string{"conda-forge", "repo.example", "custom.example"} {
		if !bytes.Contains(b, []byte(s)) {
			t.Fatalf("missing %q: %s", s, b)
		}
	}
	if len(r.Omitted) != 6 {
		t.Fatalf("%#v", r.Omitted)
	}
	fixture(t, filepath.Join(home, ".condarc"), "ssl_verify: false\n")
	if b, _ := condarc(home, info, &Report{}); !bytes.Contains(b, []byte("ssl_verify: false")) {
		t.Fatalf("boolean ssl_verify dropped: %s", b)
	}
}

func TestCondarcOmitsCredentialedChannels(t *testing.T) {
	home := t.TempDir()
	fixture(t, filepath.Join(home, ".condarc"), `channel_alias: https://user:pw-alias@conda.example
channels:
  - conda-forge
  - https://conda.example/t/tok-channel/private
  - https://conda.example/main
default_channels:
  - https://repo.example/main?access_token=tok-default
  - https://repo.example/r
custom_channels:
  corp: https://bob:pw-custom@corp.example
  public: https://public.example
`)
	r := Report{}
	b, e := condarc(home, &CondaInfo{Prefix: "/opt/conda"}, &r)
	if e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{"pw-alias", "tok-channel", "tok-default", "pw-custom", "channel_alias", "corp"} {
		if bytes.Contains(b, []byte(s)) {
			t.Fatalf("credential-bearing %q kept: %s", s, b)
		}
	}
	for _, s := range []string{"conda-forge", "conda.example/main", "repo.example/r", "public.example"} {
		if !bytes.Contains(b, []byte(s)) {
			t.Fatalf("missing %q: %s", s, b)
		}
	}
	want := []string{"condarc channel_alias (credentials)", "condarc channels (credentials)", "condarc default_channels (credentials)", "condarc custom_channels.corp (credentials)"}
	if strings.Join(r.Omitted, "|") != strings.Join(want, "|") {
		t.Fatalf("%#v", r.Omitted)
	}
	for _, o := range r.Omitted {
		if strings.Contains(o, "pw-") || strings.Contains(o, "tok-") {
			t.Fatalf("omission names a secret: %q", o)
		}
	}
}

func TestCondaMountPaths(t *testing.T) {
	home := "/home/alice"
	for _, p := range []string{"/usr/local/miniforge3", "/home/alice/miniforge3", "/opt/conda", "/data/pkgs"} {
		if e := safeCondaMount(p, home); e != nil {
			t.Errorf("%s: %v", p, e)
		}
	}
	for _, p := range []string{"/", "/usr", "/usr/local", "/opt", "/home", home, "/etc/conda", "/run/x", home + "/.ssh/x", "relative", "/a:b"} {
		if e := safeCondaMount(p, home); e == nil {
			t.Errorf("%s accepted", p)
		}
	}
	reserved := []string{"/opt/agentbox/tools", "/run/agentbox", "/home/alice/work", "/data/shared"}
	for _, p := range []string{"/opt/agentbox", "/opt/agentbox/tools/conda", "/home/alice/work", "/home/alice/work/.conda", "/data", "/data/shared/pkgs"} {
		c := &CondaInfo{Mounts: []MountIdentity{{Path: p}}}
		if e := c.CheckOverlap(reserved); e == nil || !strings.Contains(e.Error(), "overlaps") {
			t.Errorf("%s: %v", p, e)
		}
	}
	c := &CondaInfo{Mounts: []MountIdentity{{Path: "/home/alice/miniforge3"}, {Path: "/home/alice/miniforge3/pkgs"}}}
	if e := c.CheckOverlap(reserved); e != nil {
		t.Fatal(e)
	}
}

func TestRefreshFirstRunInvalidCondarcKeepsAgentboxDirs(t *testing.T) {
	home := testutil.CanonicalTempDir(t)
	run := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(home, "xdg"))
	t.Setenv("PIP_CONFIG_FILE", os.DevNull)
	fixture(t, filepath.Join(home, ".condarc"), "channels: [unterminated\n")
	r, e := Refresh(run, Options{Home: home, GOOS: "linux", Conda: &CondaInfo{Prefix: fakeCondaPrefix(t, home)}})
	if e != nil {
		t.Fatal(e)
	}
	if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "no previously generated condarc, host settings ignored") {
		t.Fatalf("%#v", r)
	}
	b, e := os.ReadFile(filepath.Join(run, "config", "condarc"))
	if e != nil || !bytes.Contains(b, []byte("pkgs_dirs")) || !bytes.Contains(b, []byte("envs_dirs")) || bytes.Contains(b, []byte("channels")) {
		t.Fatalf("%s %v", b, e)
	}
	// A later invalid edit keeps that file rather than rewriting it.
	if r, e = Refresh(run, Options{Home: home, GOOS: "linux", Conda: &CondaInfo{Prefix: filepath.Join(home, "miniforge3")}}); e != nil || !strings.Contains(r.Warnings[0], "keeping the previously generated condarc") {
		t.Fatalf("%#v %v", r, e)
	}
}
