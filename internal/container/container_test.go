//go:build darwin || linux

package container

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// fakeDocker installs a stub `docker` script for the duration of the test.
func fakeDocker(t *testing.T, script string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := dockerBin
	dockerBin = path
	t.Cleanup(func() { dockerBin = old })
}

// Labels arrive from docker inspect as a real JSON map, so a comma inside
// a label value — legal in a workspace path — survives intact.
const inspectJSON = `[{"Id":"abc123def456","Name":"/demo-app-managed-a84d21c7e2f1","State":{"Status":"running"},"Config":{"Image":"ghcr.io/keithcoredumped/agentbox-base:dev","Labels":{"agentbox.managed":"true","agentbox.schema":"1","agentbox.workspace":"/Users/alice/src/a,b","agentbox.workspace-id":"a84d21c7e2f1ffff","agentbox.project":"a-b","agentbox.profile":"default"}}}]`

const stubDocker = `#!/bin/sh
case "$1" in
  ps)      printf 'abc123def456\n' ;;
  inspect) printf '%s\n' '` + inspectJSON + `' ;;
esac
`

func TestFindParsesInspectOutput(t *testing.T) {
	fakeDocker(t, stubDocker)

	info, err := Find("a84d21c7e2f1ffff")
	if err != nil {
		t.Fatal(err)
	}
	if info == nil {
		t.Fatal("Find returned nil")
	}
	if info.Name != "demo-app-managed-a84d21c7e2f1" {
		t.Fatalf("Name = %q", info.Name)
	}
	if !info.Running() {
		t.Fatalf("State = %q, want running", info.State)
	}
	if info.Workspace() != "/Users/alice/src/a,b" {
		t.Fatalf("Workspace = %q", info.Workspace())
	}
	if info.WorkspaceID() != "a84d21c7e2f1ffff" || info.Profile() != "default" {
		t.Fatalf("labels = %v", info.Labels)
	}
}

func TestFindNotFound(t *testing.T) {
	fakeDocker(t, "#!/bin/sh\nexit 0\n")
	info, err := Find("deadbeef")
	if err != nil || info != nil {
		t.Fatalf("Find = %v, %v; want nil, nil", info, err)
	}
}

func TestDockerFailureCarriesStderr(t *testing.T) {
	fakeDocker(t, "#!/bin/sh\necho 'Cannot connect to the Docker daemon' >&2\nexit 1\n")
	_, err := List()
	if err == nil || !strings.Contains(err.Error(), "Cannot connect") {
		t.Fatalf("err = %v", err)
	}
}

func TestDockerMissing(t *testing.T) {
	old := dockerBin
	dockerBin = filepath.Join(t.TempDir(), "no-such-docker")
	t.Cleanup(func() { dockerBin = old })
	_, err := List()
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v", err)
	}
}

// ensureStub is a stateful docker: the container appears in `ps`/`inspect`
// only after `create` ran; create/start invocations are logged to a file
// for assertion.
func ensureStub(inspectJSON string) string {
	return `#!/bin/sh
dir="$(dirname "$0")"
case "$1" in
  ps)
    [ -f "$dir/created" ] && echo "cid123" ;;
  inspect)
    if [ -f "$dir/created" ]; then
      printf '%s\n' '` + inspectJSON + `'
    else
      exit 1
    fi ;;
  image)
    if [ "$3" = "--format" ]; then echo "sha256:deadbeef"; fi ;;
  create)
    echo "$@" >> "$dir/calls"; touch "$dir/created"; echo "cid123" ;;
  start)
    echo "$@" >> "$dir/calls" ;;
esac
exit 0
`
}

func ensureInspectJSON(name, id, root string) string {
	return fmt.Sprintf(`[{"Id":"cid123","Name":"/%s","State":{"Status":"running"},"Config":{"Image":"ghcr.io/keithcoredumped/agentbox-base:dev","Labels":{"agentbox.managed":"true","agentbox.workspace-id":"%s","agentbox.workspace":"%s","agentbox.profile":"default"}}}]`,
		name, id, root)
}

func TestEnsureCreatesStartsAndReuses(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	name := workspace.ContainerName(root, "default")
	fakeDocker(t, ensureStub(ensureInspectJSON(name, id, root)))

	c, created, err := Ensure(root, "default", "ghcr.io/keithcoredumped/agentbox-base:dev", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !created || c.Name != name {
		t.Fatalf("Ensure = %v, created=%v; want %s, true", c, created, name)
	}

	calls, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	create := ""
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "create ") {
			create = line
		}
	}
	for _, want := range []string{
		"--init",
		"--label agentbox.workspace-id=" + id,
		"-v " + root + ":" + root,
		"-v " + paths.RunDir(name) + ":/run/agentbox",
		"-v agentbox-home-default:/home/agent",
		"ghcr.io/keithcoredumped/agentbox-base:dev sleep infinity",
	} {
		if !strings.Contains(create, want) {
			t.Errorf("create args missing %q:\n%s", want, create)
		}
	}
	if u := platform.ContainerUser(); u != "" && !strings.Contains(create, "--user "+u) {
		t.Errorf("create args missing --user %s:\n%s", u, create)
	}

	// container.json must be written into the run dir before create.
	meta, err := os.ReadFile(filepath.Join(paths.RunDir(name), "container.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(meta), `"workspaceId": "`+id+`"`) {
		t.Fatalf("container.json = %s", meta)
	}

	// Second call must reuse the running container — no second create.
	c, created, err = Ensure(root, "default", "ghcr.io/keithcoredumped/agentbox-base:dev", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("second Ensure recreated the container")
	}
	calls, _ = os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if n := strings.Count(string(calls), "create "); n != 1 {
		t.Fatalf("create invoked %d times, want 1", n)
	}
}

func TestCreateArgsLayout(t *testing.T) {
	args := createArgs("proj-managed-abc", "/Users/alice/src/proj", "default",
		"id123", "img:tag", "sha256:x", "/host/run/proj-managed-abc")
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"create --name proj-managed-abc --init",
		"--label agentbox.managed=true",
		"--label agentbox.workspace-id=id123",
		"--label agentbox.image-digest=sha256:x",
		"-e HOME=/home/agent",
		"-e AGENTBOX_MANAGED=1",
		"-e AGENTBOX_WORKSPACE=/Users/alice/src/proj",
		"-e AGENTBOX_GUEST_PLATFORM=linux",
		"-v /Users/alice/src/proj:/Users/alice/src/proj",
		"-v /host/run/proj-managed-abc:/run/agentbox",
		"img:tag sleep infinity",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("createArgs missing %q:\n%s", want, joined)
		}
	}
}
