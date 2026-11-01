package pkgcfg

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
	"gopkg.in/yaml.v3"
)

func fixture(t *testing.T, p, s string) {
	t.Helper()
	if e := os.MkdirAll(filepath.Dir(p), 0o700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(p, []byte(s), 0o600); e != nil {
		t.Fatal(e)
	}
}
func TestUVRealTOMLMergeAndCredentials(t *testing.T) {
	d := t.TempDir()
	low := filepath.Join(d, "system")
	high := filepath.Join(d, "user")
	fixture(t, low, `cache-dir="/shared"
 index-url="https://system.example/simple"
 extra-index-url=["https://system-extra.example/simple"]
 [[index]]
 name="system"
 url="https://system.example/simple"
 [pip]
 timeout=7
 `)
	fixture(t, high, `index-url="https://user.example/simple"
 extra-index-url=["https://user-extra.example/simple"]
 [[index]]
 name="secret"
 url="https://user:private@secret.example/simple"
 default=true
 [[index]]
 name="user"
 url="https://user.example/simple"
 [pip]
 retries=3
 `)
	m, _, e := loadUV([]string{low, high})
	if e != nil {
		t.Fatal(e)
	}
	r := Report{}
	filterUV(m, "", &r)
	if m["index-url"] != "https://user.example/simple" || m["cache-dir"] != nil {
		t.Fatal(m)
	}
	a, ok := array(m["index"])
	if !ok || len(a) != 2 || a[0].(map[string]any)["name"] != "user" || a[1].(map[string]any)["name"] != "system" {
		t.Fatalf("real TOML table array merge/filter: %#v", m["index"])
	}
	extra, _ := array(m["extra-index-url"])
	if len(extra) != 2 || extra[0] != "https://user-extra.example/simple" {
		t.Fatal(extra)
	}
	pip := m["pip"].(map[string]any)
	if pip["timeout"] != int64(7) || pip["retries"] != int64(3) {
		t.Fatal(pip)
	}
	var b bytes.Buffer
	if e = toml.NewEncoder(&b).Encode(m); e != nil {
		t.Fatal(e)
	}
	if strings.Contains(b.String(), "private") || len(r.Warnings) != 1 {
		t.Fatalf("filter: %s %#v", b.String(), r)
	}
}

func TestPipPrecedenceAndMultiline(t *testing.T) {
	d := t.TempDir()
	a := filepath.Join(d, "a")
	b := filepath.Join(d, "b")
	fixture(t, a, "[global]\nindex-url = https://system.example/simple\ntimeout = 8\ncache-dir = /host\n[install]\nfind-links =\n    https://user:secret@bad.example/a\n    https://good.example/b\n")
	fixture(t, b, "[global]\nindex-url = https://user.example/simple\nextra-index-url = https://good.example/simple https://bad.example/simple?token=secret\n[install]\nretries = 4\n")
	r := Report{}
	out, e := generatePip([]string{a, b}, &r)
	if e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{"user.example", "timeout = 8", "retries = 4"} {
		if !bytes.Contains(out, []byte(s)) {
			t.Fatalf("missing %q: %s", s, out)
		}
	}
	for _, s := range []string{"secret", "cache-dir", "system.example", "find-links", "extra-index-url"} {
		if bytes.Contains(out, []byte(s)) {
			t.Fatalf("leaked %q: %s", s, out)
		}
	}
	if len(r.Warnings) != 2 || len(r.PipSources) != 2 {
		t.Fatal(r)
	}
}

func TestPipConfigFileSuppressesUser(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(home, "xdg"))
	custom := filepath.Join(home, "custom")
	fixture(t, custom, "[global]\ntimeout=1\n")
	t.Setenv("PIP_CONFIG_FILE", custom)
	paths := PipSources(home)
	for _, p := range paths {
		if strings.Contains(p, "/.pip/") || strings.Contains(p, "/.config/") {
			t.Fatal(paths)
		}
	}
	t.Setenv("PIP_CONFIG_FILE", os.DevNull)
	if len(PipSources(home)) != 0 {
		t.Fatal("/dev/null must disable all pip configs")
	}
}

func TestRefreshRepairsTamperingAndRejectsEscapingSymlink(t *testing.T) {
	home := t.TempDir()
	run := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(home, "xdg"))
	t.Setenv("PIP_CONFIG_FILE", os.DevNull)
	source := filepath.Join(home, ".config", "uv", "uv.toml")
	fixture(t, source, "index-url='https://mirror.example/simple'\ncache-dir='/host'\n")
	if _, e := Refresh(run, Options{Home: home, GOOS: "linux"}); e != nil {
		t.Fatal(e)
	}
	out := filepath.Join(run, "config", "uv.toml")
	a, _ := os.Stat(out)
	if _, e := Refresh(run, Options{Home: home, GOOS: "linux"}); e != nil {
		t.Fatal(e)
	}
	b, _ := os.Stat(out)
	if a.ModTime() != b.ModTime() {
		t.Fatal("unchanged file rewritten")
	}
	fixture(t, out, "tampered")
	if _, e := Refresh(run, Options{Home: home, GOOS: "linux"}); e != nil {
		t.Fatal(e)
	}
	data, _ := os.ReadFile(out)
	if bytes.Contains(data, []byte("tampered")) || bytes.Contains(data, []byte("/host")) || !bytes.Contains(data, []byte("mirror.example")) {
		t.Fatal(string(data))
	}
	outside := t.TempDir()
	if e := os.RemoveAll(filepath.Join(run, "config")); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(outside, filepath.Join(run, "config")); e != nil {
		t.Fatal(e)
	}
	if _, e := Refresh(run, Options{Home: home, GOOS: "linux"}); e == nil {
		t.Fatal("escaped run root through container-controlled config symlink")
	}
	if _, e := os.Stat(filepath.Join(outside, "uv.toml")); !os.IsNotExist(e) {
		t.Fatal("wrote outside run root")
	}
}

func TestCondaDetectionConfigurationAndReplacement(t *testing.T) {
	home := testutil.CanonicalTempDir(t)
	prefix := filepath.Join(home, "miniforge3")
	pkgs := filepath.Join(home, "shared", "pkgs")
	if e := os.MkdirAll(pkgs, 0o700); e != nil {
		t.Fatal(e)
	}
	exe := filepath.Join(prefix, "condabin", "conda")
	fixture(t, exe, "#!/bin/sh\nprintf '%s\\n' '{\"pkgs_dirs\":[\""+pkgs+"\"]}'\n")
	if e := os.Chmod(exe, 0o700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("CONDA_EXE", exe)
	c, e := DetectConda("")
	if e != nil {
		t.Fatal(e)
	}
	if c.Prefix != prefix || len(c.Mounts) != 2 {
		t.Fatal(c)
	}
	parsed, e := ParseCondaLabel(c.Label())
	if e != nil || parsed.Prefix != prefix {
		t.Fatal(e)
	}
	fixture(t, filepath.Join(home, ".condarc"), "channels:\n - https://user:password@mirror.example/conda\ncustom_channels:\n  foo: https://mirror.example/foo\npkgs_dirs: [/old]\nenvs_dirs: [/old-env]\n")
	b, e := condarc(home, c, &Report{})
	if e != nil {
		t.Fatal(e)
	}
	var m map[string]any
	if e = yaml.Unmarshal(b, &m); e != nil {
		t.Fatal(e)
	}
	if bytes.Contains(b, []byte("user:password")) || !bytes.Contains(b, []byte("mirror.example/foo")) || !bytes.Contains(b, []byte("conda-pkgs")) || bytes.Contains(b, []byte("/old")) {
		t.Fatal(string(b))
	}
	if changes, e := CompareConda(c); e != nil || len(changes) != 0 {
		t.Fatalf("%v %v", changes, e)
	}
	if e = os.Rename(pkgs, pkgs+".old"); e != nil {
		t.Fatal(e)
	}
	if e = os.Mkdir(pkgs, 0o700); e != nil {
		t.Fatal(e)
	}
	if changes, e := CompareConda(c); e != nil || len(changes) != 1 {
		t.Fatalf("replacement %v %v", changes, e)
	}
	if e = os.Remove(exe); e != nil {
		t.Fatal(e)
	}
	if _, e = DetectConda(prefix); e == nil || !strings.Contains(e.Error(), "agentbox upgrade --rebuild") {
		t.Fatal(e)
	}
}

func TestRefreshKeepsPreviousFileForInvalidSource(t *testing.T) {
	home := t.TempDir()
	run := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(home, "xdg"))
	uvSource := filepath.Join(home, ".config", "uv", "uv.toml")
	pipSource := filepath.Join(home, "pip.conf")
	t.Setenv("PIP_CONFIG_FILE", pipSource)
	fixture(t, uvSource, "index-url='https://good.example/simple'\n")
	fixture(t, pipSource, "[global]\ntimeout = 3\n")
	if _, e := Refresh(run, Options{Home: home, GOOS: "linux"}); e != nil {
		t.Fatal(e)
	}
	fixture(t, uvSource, "index-url = [unterminated\n")
	fixture(t, pipSource, "no section line\n")
	r, e := Refresh(run, Options{Home: home, GOOS: "linux"})
	if e != nil {
		t.Fatalf("invalid host source must not block sessions: %v", e)
	}
	if len(r.Warnings) != 2 || len(r.Errors) != 2 || !strings.Contains(r.Warnings[0], "keeping the previously generated uv.toml") {
		t.Fatalf("%#v", r)
	}
	if b, _ := os.ReadFile(filepath.Join(run, "config", "uv.toml")); !bytes.Contains(b, []byte("good.example")) {
		t.Fatalf("previous uv.toml replaced: %s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(run, "config", "pip.conf")); !bytes.Contains(b, []byte("timeout = 3")) {
		t.Fatalf("previous pip.conf replaced: %s", b)
	}
	if r := Inspect(Options{Home: home, GOOS: "linux"}); len(r.Errors) != 2 {
		t.Fatalf("doctor must see invalid sources: %#v", r)
	}
}

func TestRefreshFirstRunInvalidSourceWritesEmptyFile(t *testing.T) {
	home := t.TempDir()
	run := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(home, "xdg"))
	pipSource := filepath.Join(home, "pip.conf")
	t.Setenv("PIP_CONFIG_FILE", pipSource)
	fixture(t, filepath.Join(home, ".config", "uv", "uv.toml"), "index-url = [unterminated\n")
	fixture(t, pipSource, "no section line\n")
	r, e := Refresh(run, Options{Home: home, GOOS: "linux"})
	if e != nil {
		t.Fatal(e)
	}
	if len(r.Warnings) != 2 || len(r.Errors) != 2 {
		t.Fatalf("%#v", r)
	}
	for i, name := range []string{"uv.toml", "pip.conf"} {
		if !strings.Contains(r.Warnings[i], "no previously generated "+name+", host settings ignored") {
			t.Fatalf("warning %q", r.Warnings[i])
		}
		if b, e := os.ReadFile(filepath.Join(run, "config", name)); e != nil || len(b) != 0 {
			t.Fatalf("%s = %q %v", name, b, e)
		}
	}
}

func TestHostEnvironmentKeysOmitted(t *testing.T) {
	d := t.TempDir()
	uvSource := filepath.Join(d, "uv.toml")
	fixture(t, uvSource, `python-install-dir = "/host/python"
tool-dir = "/host/tools"
tool-bin-dir = "/host/bin"
find-links = ["/srv/wheels", "file:///srv/more", "https://wheels.example/"]
index-url = "https://mirror.example/simple"
[pip]
find-links = ["./local"]
`)
	m, _, e := loadUV([]string{uvSource})
	if e != nil {
		t.Fatal(e)
	}
	r := Report{}
	filterUV(m, "", &r)
	var b bytes.Buffer
	if e = toml.NewEncoder(&b).Encode(m); e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{"/host", "/srv", "./local"} {
		if strings.Contains(b.String(), s) {
			t.Fatalf("host path %q kept: %s", s, b.String())
		}
	}
	if !strings.Contains(b.String(), "wheels.example") || !strings.Contains(b.String(), "mirror.example") || len(r.Omitted) != 6 {
		t.Fatalf("%s %#v", b.String(), r)
	}
	pipSource := filepath.Join(d, "pip.conf")
	fixture(t, pipSource, "[global]\nfind-links =\n    /srv/wheels\n    https://wheels.example/\n[install]\nfind-links = file:///srv/only\n")
	r = Report{}
	out, e := generatePip([]string{pipSource}, &r)
	if e != nil {
		t.Fatal(e)
	}
	if bytes.Contains(out, []byte("/srv")) || !bytes.Contains(out, []byte("wheels.example")) || bytes.Contains(out, []byte("[install]")) || len(r.Omitted) != 2 {
		t.Fatalf("%s %#v", out, r)
	}
}

func TestPipSectionCaseAndDashedKeys(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "pip.conf")
	fixture(t, p, "[global]\n--index-url = https://mirror.example/simple\n[Global]\ntimeout = 9\n")
	r := Report{}
	out, e := generatePip([]string{p}, &r)
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Contains(out, []byte("[global]\nindex-url = https://mirror.example/simple\n")) || !bytes.Contains(out, []byte("[Global]\ntimeout = 9\n")) {
		t.Fatalf("%s", out)
	}
}

func TestCredentialURLDetection(t *testing.T) {
	for _, s := range []string{
		"https://mirror.example/simple",
		"https://mirror.example/simple?keyword=x",
		"https://mirror.example/simple?monkey=1&tokens_page=2",
		"https://mirror.example/test/simple",
		"conda-forge",
		"/srv/wheels",
	} {
		if unsafeURL(s) {
			t.Errorf("false positive: %s", s)
		}
	}
	for _, s := range []string{
		"https://user:pw@mirror.example/simple",
		"https://mirror.example/simple?api_key=x",
		"https://mirror.example/simple?authToken=x",
		"https://mirror.example/simple?password=x",
		"https://conda.anaconda.org/t/abc/channel",
		"https://good.example/simple https://bad.example/?access_token=x",
	} {
		if !unsafeURL(s) {
			t.Errorf("missed credential: %s", s)
		}
	}
}

func TestRefreshRemovesGeneratedFilesOutsideLinux(t *testing.T) {
	run := t.TempDir()
	for _, p := range []string{"config/uv.toml", "config/pip.conf", "config/condarc"} {
		fixture(t, filepath.Join(run, p), "old")
	}
	if e := os.MkdirAll(filepath.Join(run, "tools", "bin"), 0o700); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink("/opt/conda/condabin/conda", filepath.Join(run, "tools", "bin", "conda")); e != nil {
		t.Fatal(e)
	}
	if _, e := Refresh(run, Options{Home: t.TempDir(), GOOS: "darwin"}); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{"config/uv.toml", "config/pip.conf", "config/condarc", "tools/bin/conda"} {
		if _, e := os.Lstat(filepath.Join(run, p)); !os.IsNotExist(e) {
			t.Fatalf("%s not removed: %v", p, e)
		}
	}
}
