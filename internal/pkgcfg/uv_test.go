package pkgcfg

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefreshUVCacheSurvivesInvalidHostConfigAndGrantChange(t *testing.T) {
	home, run := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_CONFIG_DIRS", filepath.Join(home, "etc"))
	source := filepath.Join(home, "config", "uv", "uv.toml")
	fixture(t, source, "cache-dir = '/host/cache'\nindex-url = 'https://example.org/simple'\n")
	opts := Options{Home: home, GOOS: "linux"}
	if _, e := Refresh(run, opts); e != nil {
		t.Fatal(e)
	}
	fixture(t, source, "broken = [")
	opts.UVCacheDir = "/opt/agentbox/cache/uv/merged"
	r, e := Refresh(run, opts)
	if e != nil || len(r.Warnings) == 0 {
		t.Fatalf("%+v %v", r, e)
	}
	b, e := os.ReadFile(filepath.Join(run, "config", "uv.toml"))
	if e != nil || !strings.Contains(string(b), opts.UVCacheDir) || !strings.Contains(string(b), "https://example.org/simple") {
		t.Fatalf("%s %v", b, e)
	}
	opts.UVCacheDir = ""
	if _, e = Refresh(run, opts); e != nil {
		t.Fatal(e)
	}
	b, e = os.ReadFile(filepath.Join(run, "config", "uv.toml"))
	if e != nil || strings.Contains(string(b), "cache-dir") {
		t.Fatalf("revoked cache: %s %v", b, e)
	}
	opts.UVCacheDir = "/opt/agentbox/cache/uv/merged"
	fresh := t.TempDir()
	if _, e = Refresh(fresh, opts); e != nil {
		t.Fatal(e)
	}
	b, e = os.ReadFile(filepath.Join(fresh, "config", "uv.toml"))
	if e != nil || !strings.Contains(string(b), opts.UVCacheDir) {
		t.Fatalf("first-run fallback lost cache: %s %v", b, e)
	}
}

func TestUVHardlinkOverrideAndRetainedConfig(t *testing.T) {
	home, run := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_CONFIG_DIRS", t.TempDir())
	source := filepath.Join(home, "uv", "uv.toml")
	fixture(t, source, "link-mode = 'copy'\nindex-url = 'https://example.org/simple'\n")
	opts := Options{Home: home, GOOS: "linux", UVCacheDir: "/cache/merged", UVLinkMode: "hardlink"}
	r, e := Refresh(run, opts)
	if e != nil || !r.UVLinkModeOverridden {
		t.Fatal(r, e)
	}
	b, e := os.ReadFile(filepath.Join(run, "config", "uv.toml"))
	if e != nil || !strings.Contains(string(b), `link-mode = "hardlink"`) {
		t.Fatalf("%s %v", b, e)
	}
	fixture(t, source, "broken = [")
	fixture(t, filepath.Join(run, "config", "uv.toml"), "link-mode = 'clone'\nindex-url = 'https://example.org/simple'\n")
	r, e = Refresh(run, opts)
	if e != nil || !r.UVLinkModeOverridden {
		t.Fatal(r, e)
	}
	b, _ = os.ReadFile(filepath.Join(run, "config", "uv.toml"))
	if !strings.Contains(string(b), `link-mode = "hardlink"`) || !strings.Contains(string(b), "https://example.org/simple") {
		t.Fatal(string(b))
	}
	opts.UVLinkMode = ""
	opts.UVCacheDir = ""
	fixture(t, source, "link-mode = 'copy'\n")
	if _, e = Refresh(run, opts); e != nil {
		t.Fatal(e)
	}
	b, _ = os.ReadFile(filepath.Join(run, "config", "uv.toml"))
	if !strings.Contains(string(b), `link-mode = "copy"`) {
		t.Fatal(string(b))
	}
}
