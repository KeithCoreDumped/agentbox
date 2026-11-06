//go:build darwin || linux

package cli

import (
	"archive/tar"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/proxy"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
)

const (
	pullBase = "example.test/agentbox-base:e1-r2"
	pullEnv  = "example.test/agentbox-env:e1-r2"
)

// pullDocker is a docker stub for `agentbox pull` driven by marker files
// in dir: base-fail, env-fail and proxy-fail fail that pull; present makes
// the base image local; labels holds its labels; manifest.tar is what
// `docker cp` of the env image returns. Every call is appended to dir/log.
type pullDocker struct{ dir string }

func newPullDocker(t *testing.T) pullDocker {
	t.Helper()
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
%s
d=%q
echo "$*" >> "$d/log"
fail() { echo "Error response from daemon: $1" >&2; exit 1; }
case "$1" in
  pull)
    case "$*" in
      *--platform*) [ -f "$d/env-fail" ] && fail "env manifest unavailable" ;;
      *agentbox-base*) [ -f "$d/base-fail" ] && fail "registry unreachable" ;;
      *) [ -f "$d/proxy-fail" ] && fail "proxy image unavailable" ;;
    esac ;;
  image)
    [ -f "$d/present" ] || fail "No such image"
    case "$*" in
      *Config.Labels*) if [ -f "$d/labels" ]; then "$cat" "$d/labels"; else echo '{}'; fi ;;
      *{{.Id}}*) echo sha256:0123 ;;
    esac ;;
  create) echo cid-env ;;
  cp) "$cat" "$d/manifest.tar" ;;
esac
exit 0
`, testutil.ShellTools(t, "cat"), dir)
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return pullDocker{dir}
}

func (d pullDocker) mark(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(d.dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// versioned makes the base image a local e1-r2 image whose env image
// carries a matching manifest.
func (d pullDocker) versioned(t *testing.T) {
	t.Helper()
	d.mark(t, "present", "")
	d.mark(t, "labels", `{"io.agentbox.compat-epoch":"1","io.agentbox.revision":"2"}`)
	body := []byte(`{"schemaVersion":1,"compatEpoch":1,"revision":2}`)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	tw.Write(body)
	tw.Close()
	d.mark(t, "manifest.tar", buf.String())
}

func (d pullDocker) log() string {
	b, _ := os.ReadFile(filepath.Join(d.dir, "log"))
	return string(b)
}

func (d pullDocker) pulls() []string {
	var out []string
	for _, l := range strings.Split(d.log(), "\n") {
		if strings.HasPrefix(l, "pull ") {
			out = append(out, l)
		}
	}
	return out
}

// pullEnvSetup isolates host state, runs from an unmanaged directory and
// writes config.toml with the given extra body.
func pullEnvSetup(t *testing.T, extra string) pullDocker {
	t.Helper()
	verbEnv(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	writeConfig(t, "[image]\ntag = \""+pullBase+"\"\n"+extra)
	return newPullDocker(t)
}

func runPull(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Run(append([]string{"pull"}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

// Without [proxy], pull fetches the base image then its env manifest,
// from a directory that is not a managed workspace.
func TestPullBaseAndManifest(t *testing.T) {
	d := pullEnvSetup(t, "")
	d.versioned(t)
	code, out, errb := runPull()
	if code != 0 {
		t.Fatalf("pull %d: %s", code, errb)
	}
	want := []string{"pull " + pullBase, "pull --platform linux/amd64 " + pullEnv}
	if got := d.pulls(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("pulls = %q, want %q", got, want)
	}
	if out != "Pulled "+pullBase+"\nPulled "+pullEnv+"\n" {
		t.Fatalf("stdout = %q", out)
	}
	if strings.Contains(errb, "not inside a managed workspace") {
		t.Fatalf("pull needed a workspace: %s", errb)
	}
}

// A failed base pull exits 1 whether or not the image is local; upgrade's
// fallback to the local image does not apply.
func TestPullBaseFailureExits1(t *testing.T) {
	for _, present := range []bool{false, true} {
		t.Run(fmt.Sprintf("present=%v", present), func(t *testing.T) {
			d := pullEnvSetup(t, "")
			if present {
				d.versioned(t)
			}
			d.mark(t, "base-fail", "")
			code, out, errb := runPull()
			if code != 1 || out != "" || !strings.Contains(errb, "Agentbox: pull failed: pull "+pullBase) || strings.Contains(errb, "using the local image") {
				t.Fatalf("code %d stdout %q stderr %q", code, out, errb)
			}
			if got := d.pulls(); len(got) != 1 {
				t.Fatalf("pulls after base failure: %q", got)
			}
		})
	}
}

func TestPullVersionedManifestFailureExits1(t *testing.T) {
	d := pullEnvSetup(t, "")
	d.versioned(t)
	d.mark(t, "env-fail", "")
	code, out, errb := runPull()
	if code != 1 || out != "" || !strings.Contains(errb, "cannot pull target environment manifest") {
		t.Fatalf("code %d stdout %q stderr %q", code, out, errb)
	}
}

// An unversioned image has no env image: pull notes it and succeeds.
func TestPullUnversionedWithoutManifest(t *testing.T) {
	d := pullEnvSetup(t, "")
	d.mark(t, "present", "")
	d.mark(t, "env-fail", "")
	code, out, errb := runPull()
	if code != 0 || out != "Pulled "+pullBase+"\n" || !strings.Contains(errb, "environment manifest") {
		t.Fatalf("code %d stdout %q stderr %q", code, out, errb)
	}
}

func TestPullProxyImage(t *testing.T) {
	d := pullEnvSetup(t, hostProxy)
	d.versioned(t)
	code, out, errb := runPull()
	if code != 0 {
		t.Fatalf("pull %d: %s", code, errb)
	}
	if got := d.pulls(); len(got) != 3 || got[2] != "pull "+proxy.DefaultImage {
		t.Fatalf("pulls = %q", got)
	}
	if !strings.HasSuffix(out, "Pulled "+proxy.DefaultImage+"\n") {
		t.Fatalf("stdout = %q", out)
	}
	for _, l := range strings.Split(strings.TrimSpace(d.log()), "\n") {
		if f := strings.Fields(l); len(f) > 0 && (f[0] == "run" || f[0] == "start" || f[0] == "network" || f[0] == "ps") {
			t.Fatalf("pull touched containers: %q", l)
		}
	}

	d.mark(t, "proxy-fail", "")
	code, out, errb = runPull()
	if code != 1 || out != "" || !strings.Contains(errb, "Agentbox: pull failed: pull "+proxy.DefaultImage) {
		t.Fatalf("proxy failure: code %d stdout %q stderr %q", code, out, errb)
	}
}

func TestPullRejectsArguments(t *testing.T) {
	d := pullEnvSetup(t, "")
	for _, args := range [][]string{{"."}, {"--all"}, {"--image", "x"}} {
		if code, _, errb := runPull(args...); code != 2 || !strings.Contains(errb, "pull takes no arguments") {
			t.Fatalf("%v: code %d %s", args, code, errb)
		}
	}
	if got := d.pulls(); len(got) != 0 {
		t.Fatalf("pulled with bad arguments: %q", got)
	}
}
