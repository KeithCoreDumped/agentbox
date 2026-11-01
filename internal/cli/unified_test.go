//go:build darwin || linux

package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

func TestUnifiedStatusDoctorSameReadOnlyAssessment(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	root, err := workspace.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workspace.Manage(root, "default")
	id := workspace.ID(root, "default")
	st := envstate.File{SchemaVersion: 1, ActiveGeneration: 1, ContainerID: "cid"}
	data, _ := json.Marshal(st)
	os.MkdirAll(filepath.Dir(paths.EnvStateFile(id)), 0700)
	os.WriteFile(paths.EnvStateFile(id), data, 0600)
	var status, doctor, stderr bytes.Buffer
	if code := Run([]string{"status", root}, &status, &stderr); code != 1 {
		t.Fatalf("status exit %d", code)
	}
	if code := Run([]string{"doctor"}, &doctor, &stderr); code != 1 {
		t.Fatalf("doctor exit %d", code)
	}
	want := "management metadata requires migration; run `agentbox upgrade` (metadata is backed up first)"
	if !strings.Contains(status.String(), want) || !strings.Contains(doctor.String(), want) {
		t.Fatalf("inconsistent assessment:\n%s\n%s", status.String(), doctor.String())
	}
	got, _ := os.ReadFile(paths.EnvStateFile(id))
	if !bytes.Equal(got, data) {
		t.Fatal("diagnostics migrated metadata")
	}
	if _, err := os.Stat(paths.EnvStateFile(id) + ".schema1.backup"); !os.IsNotExist(err) {
		t.Fatal("diagnostics created migration backup")
	}
}
func TestUnifiedDoctorNeverRunsContainers(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	file := mustLookPath(t, "docker")
	body, _ := os.ReadFile(file)
	// Fail every state-changing Docker verb, including throwaway probes.
	body = bytes.Replace(body, []byte("case \"$1\" in"), []byte("case \"$1\" in\n run|exec|create|start|stop|pull|commit|rm) echo unexpected-mutation >&2; exit 99 ;;"), 1)
	os.WriteFile(file, body, 0755)
	var out bytes.Buffer
	if code := Run([]string{"doctor"}, &out, &out); code != 0 {
		t.Fatalf("doctor tried mutation or failed: %d\n%s", code, out.String())
	}
}
func TestUnifiedAllContinuesAfterFailure(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	roots := []string{filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")}
	for _, root := range roots {
		os.MkdirAll(root, 0700)
		workspace.Manage(root, "default")
	}
	var visited []string
	var out bytes.Buffer
	code, handled := runAll([]string{"--all", "--allow-shadow"}, &out, &out, func(args []string, _ io.Writer, _ io.Writer) int {
		visited = append(visited, args[len(args)-1])
		if args[0] != "--allow-shadow" {
			t.Fatal("lost flags")
		}
		if len(visited) == 1 {
			return 1
		}
		return 0
	})
	if !handled || code != 1 || len(visited) != 2 || !strings.Contains(out.String(), "1 succeeded, 1 failed or busy") {
		t.Fatalf("all result %d %v %v %s", code, handled, visited, out.String())
	}
}
func TestUnifiedRetiredCommandsAreRemoved(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, args := range [][]string{{"inspect"}, {"recreate"}, {"container", "remove"}, {"image", "update"},
		{"rm"}, {"start"}, {"home", "list"}, {"home", "export"}, {"home", "backup"}, {"home", "restore"}, {"home", "rm"}, {"home", "import"}, {"image", "pull"}} {
		var out bytes.Buffer
		if code := Run(args, &out, &out); code != 2 || !strings.Contains(out.String(), "unknown command") {
			t.Fatalf("retired command %v: exit %d %s", args, code, out.String())
		}
	}
	var out bytes.Buffer
	Run([]string{"help"}, &out, &out)
	for _, name := range []string{"agentbox inspect", "agentbox recreate", "agentbox container remove", "pull|update", "--retry",
		"agentbox rm", "agentbox start", "agentbox home", "image pull", "rollback", "prune", "init", "--rebuild", "--allow-shadow", "--overwrite-components", "proxy check", "restart"} {
		if strings.Contains(out.String(), name) {
			t.Fatalf("retired help %s", name)
		}
	}
}

// A container removed outside Agentbox: status points at reset (plan
// 261102-cli-workspace-unit §3.3) and unmanage clears the leftover state.
func TestExternallyRemovedContainerPointsToReset(t *testing.T) {
	setupDoctor(t, "2.0.5", "2.0.5", false)
	file := mustLookPath(t, "docker")
	body, _ := os.ReadFile(file)
	body = bytes.Replace(body, []byte("case \"$1\" in"), []byte("case \"$1\" in\n  inspect) echo \"Error: No such object: $2\" >&2; exit 1 ;;"), 1)
	os.WriteFile(file, body, 0755)
	root, err := workspace.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workspace.Manage(root, "default")
	id := workspace.ID(root, "default")
	if err := envstate.SeedActive(id, "cidgone", "ws-g1", 1); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := Run([]string{"status", root}, &out, &errb); code != 1 || !strings.Contains(out.String(), "container ws-g1 was removed outside Agentbox") || !strings.Contains(out.String(), "agentbox reset") {
		t.Fatalf("status exit %d:\n%s%s", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := Run([]string{"list"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "container missing (agentbox reset)") {
		t.Fatalf("list exit %d:\n%s%s", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := Run([]string{"unmanage", root, "--yes"}, &out, &errb); code != 0 {
		t.Fatalf("unmanage exit %d:\n%s%s", code, out.String(), errb.String())
	}
	if st, err := envstate.Load(id); err != nil || st != nil {
		t.Fatalf("state not cleared: %+v %v", st, err)
	}
	if entries, _ := workspace.Entries(); len(entries) != 0 {
		t.Fatalf("registry kept: %v", entries)
	}
}
