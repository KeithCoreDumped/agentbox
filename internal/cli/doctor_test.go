//go:build darwin || linux

package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// setupDoctor builds the PATH layout doctor inspects: the private shim
// dir ($HOME/.local/lib/agentbox/bin) first, then a bin dir holding a
// stub docker and real claude/codex stubs that print cliVersion for
// --version. imageReply is what `docker run --rm <img> <cli> --version`
// prints; imageMissing makes `docker image inspect` fail.
func setupDoctor(t *testing.T, cliVersion, imageReply string, imageMissing bool) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("AGENTBOX_CODEX_BASE_URL", "")
	t.Setenv("AGENTBOX_CODEX_API_KEY", "")

	shimDir := filepath.Join(home, ".local", "lib", "agentbox", "bin")
	binDir := t.TempDir()
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}

	imageCase := "exit 0"
	if imageMissing {
		imageCase = `echo "Error: No such image: x" >&2; exit 1`
	}
	docker := fmt.Sprintf(`#!/bin/sh
case "$1" in
  version) echo "28.4.0" ;;
  image) %s ;;
  run)
    for a in "$@"; do
      [ "$a" = "--aux-protocol" ] && { echo 2; exit 0; }
    done
    echo "%s"
    ;;
esac
exit 0
`, imageCase, imageReply)
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(docker), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude", "codex"} {
		cli := fmt.Sprintf("#!/bin/sh\necho '%s'\n", cliVersion)
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(cli), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+binDir)
}

func TestDoctorHealthy(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)

	var out, errb bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &errb); code != 0 {
		t.Fatalf("doctor exit = %d:\n%s", code, out.String())
	}
	for _, want := range []string{
		"[ok]   docker: server version",
		"[ok]   image ghcr.io/keithcoredumped/agentbox-base:dev present",
		"[ok]   shim dir",
		"[ok]   host claude resolves",
		"[ok]   image claude 2.0.5 <= host 2.0.5",
		"[ok]   image agentbox-exec aux protocol 2",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("doctor output missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "[fail]") {
		t.Errorf("unexpected failure:\n%s", out.String())
	}
}

func TestDoctorWarnsLoopbackProxy(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	for _, k := range []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY"} {
		t.Setenv(k, "")
	}
	t.Setenv("https_proxy", "http://127.0.0.1:50937")
	t.Setenv("HTTP_PROXY", "http://10.0.0.2:3128")

	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 0 {
		t.Fatalf("doctor exit = %d, want 0 (warning only):\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "[warn] https_proxy point at loopback") {
		t.Errorf("want loopback proxy warning:\n%s", out.String())
	}
	if strings.Contains(out.String(), "50937") || strings.Contains(out.String(), "HTTP_PROXY point") {
		t.Errorf("doctor leaked a value or flagged a non-loopback proxy:\n%s", out.String())
	}
}

func TestDoctorImageMissingHintsPull(t *testing.T) {
	setupDoctor(t, "2.0.5", "", true)

	var out, errb bytes.Buffer
	code := Run([]string{"doctor"}, &out, &errb)
	if code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "agentbox image pull") {
		t.Fatalf("want pull hint:\n%s", out.String())
	}
}

func TestDoctorShimDirMissing(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	// Drop the shim dir from PATH; only the real bin dir remains.
	pathEnv := os.Getenv("PATH")
	dirs := filepath.SplitList(pathEnv)
	t.Setenv("PATH", dirs[len(dirs)-1])

	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "not on PATH") {
		t.Fatalf("want shim-dir failure:\n%s", out.String())
	}
}

func TestDoctorImageNewerThanHostFails(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "9.9.9 (Claude Code)", false)

	var out bytes.Buffer
	code := Run([]string{"doctor"}, &out, &out)
	if code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "newer than host") {
		t.Fatalf("want version-constraint failure:\n%s", out.String())
	}
}

func TestDoctorCodexBridge(t *testing.T) {
	const key = "sk-doctor-SECRET"
	const oauth = `{"tokens":{"access_token":"` + key + `"}}`
	for _, tc := range []struct {
		name, auth, config string
		mode               os.FileMode
		env                map[string]string
		want               []string
		code               int
	}{
		{name: "host api key", auth: `{"OPENAI_API_KEY":"` + key + `"}`, mode: 0o600,
			want: []string{"[ok]   codex credential source: host", "[ok]   codex endpoint", "holds a supported API-key login"}},
		{name: "host loose perms", auth: `{"OPENAI_API_KEY":"` + key + `"}`, mode: 0o644,
			want: []string{"chmod 600"}},
		{name: "host oauth", auth: oauth, mode: 0o600,
			want: []string{"[fail] codex auth:"}, code: 1},
		{name: "host provider without base_url", auth: `{"OPENAI_API_KEY":"` + key + `"}`, mode: 0o600,
			config: "model_provider = \"gw\"\n[model_providers.gw]\nwire_api = \"responses\"\n",
			want:   []string{"[fail] codex endpoint:", "no base_url"}, code: 1},
		{name: "env ignores auth.json", auth: oauth, mode: 0o600,
			env:  map[string]string{"AGENTBOX_CODEX_BASE_URL": "https://gw.example/v1", "AGENTBOX_CODEX_API_KEY": key},
			want: []string{"[ok]   codex credential source: env", "[ok]   codex endpoint"}},
		{name: "env bad url", mode: 0o600,
			env:  map[string]string{"AGENTBOX_CODEX_BASE_URL": "gw.example", "AGENTBOX_CODEX_API_KEY": key},
			want: []string{"[fail] codex endpoint: AGENTBOX_CODEX_BASE_URL must be an absolute"}, code: 1},
		{name: "url only", mode: 0o600,
			env:  map[string]string{"AGENTBOX_CODEX_BASE_URL": "https://gw.example/v1"},
			want: []string{"[fail] codex credentials: AGENTBOX_CODEX_BASE_URL is set but AGENTBOX_CODEX_API_KEY is not"}, code: 1},
		{name: "key only", mode: 0o600,
			env:  map[string]string{"AGENTBOX_CODEX_API_KEY": key},
			want: []string{"[fail] codex credentials: AGENTBOX_CODEX_API_KEY is set but AGENTBOX_CODEX_BASE_URL is not"}, code: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupDoctor(t, "2.0.5", "2.0.5", false)
			codexHome := t.TempDir()
			if tc.auth != "" {
				authPath := filepath.Join(codexHome, "auth.json")
				if err := os.WriteFile(authPath, []byte(tc.auth), tc.mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(authPath, tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			if tc.config != "" {
				if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(tc.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("CODEX_HOME", codexHome)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			var out bytes.Buffer
			if code := Run([]string{"doctor"}, &out, &out); code != tc.code {
				t.Fatalf("doctor exit = %d, want %d:\n%s", code, tc.code, out.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("doctor output missing %q:\n%s", want, out.String())
				}
			}
			if strings.Contains(out.String(), key) || strings.Contains(out.String(), "gw.example") {
				t.Errorf("doctor printed the key or endpoint:\n%s", out.String())
			}
		})
	}
}

func TestDoctorCodexBridgeAbsentOnlyWarns(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 0 {
		t.Fatalf("doctor exit = %d, want 0:\n%s", code, out.String())
	}
	for _, want := range []string{"codex credential source: host", "[warn] ", "auth.json not found"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("doctor output missing %q:\n%s", want, out.String())
		}
	}
}

func TestDoctorClaudeSettingsBadJSONFails(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	dir := filepath.Join(os.Getenv("HOME"), ".claude")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"model":`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "[fail] claude settings:") {
		t.Fatalf("want settings parse failure:\n%s", out.String())
	}
}

func TestDoctorAuxProtocolMismatchFails(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	// Replace docker so --aux-protocol is unimplemented (old image).
	binDir := filepath.Dir(mustLookPath(t, "docker"))
	stub := `#!/bin/sh
case "$1" in
  version) echo "28.4.0" ;;
  image) exit 0 ;;
  run)
    echo "agentbox-exec: usage: ..." >&2
    exit 90
    ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "aux protocol 0, host 2") {
		t.Fatalf("want protocol mismatch:\n%s", out.String())
	}
}

func mustLookPath(t *testing.T, name string) string {
	t.Helper()
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	t.Fatalf("%s not on PATH", name)
	return ""
}

func TestDoctorCorruptConfigFails(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("{not toml"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	code := Run([]string{"doctor"}, &out, &out)
	if code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "cannot read") {
		t.Fatalf("want config failure:\n%s", out.String())
	}
}

// TestInspectShowsContainer covers `agentbox inspect`: registry data plus
// the live container discovered via labels.
func TestInspectShowsContainer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	id := workspace.ID(canonical, workspace.DefaultProfile)
	name := workspace.ContainerName(canonical, workspace.DefaultProfile)

	dockerDir := t.TempDir()
	inspect := fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Image":"ghcr.io/keithcoredumped/agentbox-base:dev","Labels":{"agentbox.managed":"true","agentbox.workspace-id":"%s","agentbox.workspace":%q,"agentbox.profile":"default","agentbox.image":"ghcr.io/keithcoredumped/agentbox-base:dev"}}}]`,
		name, id, canonical)
	stub := fmt.Sprintf(`#!/bin/sh
case "$1" in
  ps) printf 'cid123\n' ;;
  inspect) printf '%%s\n' '%s' ;;
esac
`, inspect)
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dockerDir)

	var out, errb bytes.Buffer
	if code := Run([]string{"inspect", root}, &out, &errb); code != 0 {
		t.Fatalf("inspect exit = %d, stderr = %s", code, errb.String())
	}
	for _, want := range []string{canonical, "default", id, name, "running"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("inspect output missing %q:\n%s", want, out.String())
		}
	}
}

func TestInspectUnmanaged(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out, errb bytes.Buffer
	if code := Run([]string{"inspect", t.TempDir()}, &out, &errb); code != 1 {
		t.Fatalf("inspect exit = %d, want 1", code)
	}
	if !strings.Contains(errb.String(), "not inside a managed workspace") {
		t.Fatalf("stderr = %q", errb.String())
	}
}

// TestListMarksStaleContainer covers the dev-order-7 list check: a
// container whose image label differs from the configured tag is stale
// (design 02 §5).
func TestListMarksStaleContainer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	id := workspace.ID(canonical, workspace.DefaultProfile)
	name := workspace.ContainerName(canonical, workspace.DefaultProfile)

	dockerDir := t.TempDir()
	inspect := fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Image":"ghcr.io/keithcoredumped/agentbox-base:old","Labels":{"agentbox.managed":"true","agentbox.workspace-id":"%s","agentbox.workspace":%q,"agentbox.profile":"default","agentbox.image":"ghcr.io/keithcoredumped/agentbox-base:old"}}}]`,
		name, id, canonical)
	stub := fmt.Sprintf(`#!/bin/sh
case "$1" in
  ps) printf 'cid123\n' ;;
  inspect) printf '%%s\n' '%s' ;;
esac
`, inspect)
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dockerDir)

	var out, errb bytes.Buffer
	if code := Run([]string{"list"}, &out, &errb); code != 0 {
		t.Fatalf("list exit = %d, stderr = %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "stale") {
		t.Fatalf("want stale note for outdated image:\n%s", out.String())
	}
}

// TestListMarksStaleSameTag covers the same-tag update case: the image
// label still matches the configured tag, but the tag now resolves to a
// different local digest than the container was created with
// (design 02 §5).
func TestListMarksStaleSameTag(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	id := workspace.ID(canonical, workspace.DefaultProfile)
	name := workspace.ContainerName(canonical, workspace.DefaultProfile)

	dockerDir := t.TempDir()
	// The container label records the OLD digest; the tag now resolves
	// to sha256:newdigest via `docker image inspect --format`.
	inspect := fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Image":"ghcr.io/keithcoredumped/agentbox-base:dev","Labels":{"agentbox.managed":"true","agentbox.workspace-id":"%s","agentbox.workspace":%q,"agentbox.profile":"default","agentbox.image":"ghcr.io/keithcoredumped/agentbox-base:dev","agentbox.image-digest":"sha256:olddigest"}}}]`,
		name, id, canonical)
	stub := fmt.Sprintf(`#!/bin/sh
case "$1" in
  ps) printf 'cid123\n' ;;
  image) [ "$3" = "--format" ] && echo "sha256:newdigest" ;;
  inspect) printf '%%s\n' '%s' ;;
esac
`, inspect)
	if err := os.WriteFile(filepath.Join(dockerDir, "docker"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dockerDir)

	var out, errb bytes.Buffer
	if code := Run([]string{"list"}, &out, &errb); code != 0 {
		t.Fatalf("list exit = %d, stderr = %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "stale") {
		t.Fatalf("same-tag digest change must mark stale:\n%s", out.String())
	}
}

func TestDoctorGrantFileError(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	path := grants.FilePath(canonical, workspace.DefaultProfile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("workspace = \"/nope\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 1 {
		t.Fatalf("doctor exit = %d, want 1:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "grant ") || !strings.Contains(out.String(), "[fail]") {
		t.Fatalf("want grant failure:\n%s", out.String())
	}
}

func TestDoctorOrphanGrantFile(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agentbox", "workspaces")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(dir, "oldproj-deadbeef.toml")
	if err := os.WriteFile(orphan, []byte("workspace = \"/old\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 0 {
		t.Fatalf("orphan is a warning, exit = %d:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "orphan grant file") {
		t.Fatalf("want orphan warning:\n%s", out.String())
	}
}

func TestDoctorGrantParses(t *testing.T) {
	setupDoctor(t, "2.0.5 (Claude Code)", "2.0.5 (Claude Code)", false)
	root := t.TempDir()
	canonical, err := workspace.Canonicalize(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Manage(canonical, workspace.DefaultProfile); err != nil {
		t.Fatal(err)
	}
	mount := doctorMountFixture(t)
	path := grants.FilePath(canonical, workspace.DefaultProfile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + canonical + "\"\n\n[[mount]]\npath = \"" + mount + "\"\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	_ = Run([]string{"doctor"}, &out, &out)
	if !strings.Contains(out.String(), "grant "+path+" parses") {
		t.Fatalf("want grant parse ok:\n%s", out.String())
	}
}

func doctorMountFixture(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	if dirs := platform.DockerShareableDirs(); len(dirs) > 0 {
		base = filepath.Join("/tmp", "agentbox-grant-doctor-test")
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		dir, err := os.MkdirTemp(base, "m")
		if err != nil {
			t.Fatal(err)
		}
		base = dir
	}
	canon, err := workspace.Canonicalize(base)
	if err != nil {
		t.Fatal(err)
	}
	return canon
}

func TestReplacedMounts(t *testing.T) {
	parent := t.TempDir()
	src := filepath.Join(parent, "toolchain")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir := t.TempDir()
	g := grants.Grant{Mounts: []grants.Mount{{Path: src, Mode: grants.MountModeRO}}}
	if err := grants.WriteSnapshot(runDir, g); err != nil {
		t.Fatal(err)
	}
	if got := replacedMounts(runDir); len(got) != 0 {
		t.Fatalf("unchanged source reported replaced: %v", got)
	}
	// Swap the directory for a new one at the same path, as an unpacked
	// toolchain upgrade would.
	if err := os.Rename(src, src+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := replacedMounts(runDir); len(got) != 1 || got[0] != src {
		t.Fatalf("replacedMounts = %v, want [%s]", got, src)
	}
	if got := replacedMounts(t.TempDir()); got != nil {
		t.Fatalf("missing snapshot must report none: %v", got)
	}
}

func TestParseGlibc(t *testing.T) {
	for _, tc := range []struct {
		in           string
		major, minor int
		ok           bool
	}{
		{"glibc 2.36", 2, 36, true},
		{"glibc 2.39\n", 2, 39, true},
		{"2.28", 2, 28, true},
		{"glibc 2.35-0ubuntu3", 2, 35, true},
		{"glibc", 0, 0, false},
		{"musl", 0, 0, false},
	} {
		major, minor, ok := parseGlibc(tc.in)
		if ok != tc.ok || (ok && (major != tc.major || minor != tc.minor)) {
			t.Errorf("parseGlibc(%q) = %d, %d, %v", tc.in, major, minor, ok)
		}
	}
}

func TestGlibcNewer(t *testing.T) {
	for _, tc := range []struct {
		host, image string
		want        bool
	}{
		{"glibc 2.39", "glibc 2.36", true},
		{"glibc 2.36", "glibc 2.36", false},
		{"glibc 2.31", "glibc 2.36", false},
		{"glibc 3.0", "glibc 2.36", true},
		{"garbage", "glibc 2.36", false},
	} {
		if got := glibcNewer(tc.host, tc.image); got != tc.want {
			t.Errorf("glibcNewer(%q, %q) = %v, want %v", tc.host, tc.image, got, tc.want)
		}
	}
}
