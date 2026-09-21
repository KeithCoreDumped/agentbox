//go:build darwin || linux

package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
  run) echo "%s" ;;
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
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("doctor output missing %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "[fail]") {
		t.Errorf("unexpected failure:\n%s", out.String())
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
