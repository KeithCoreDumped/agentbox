//go:build darwin || linux

package container

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
const inspectJSON = `[{"Id":"abc123def456","Name":"/demo-app-managed-a84d21c7e2f1","State":{"Status":"running"},"Config":{"Image":"agentbox/base:dev","Labels":{"agentbox.managed":"true","agentbox.schema":"1","agentbox.workspace":"/Users/alice/src/a,b","agentbox.workspace-id":"a84d21c7e2f1ffff","agentbox.project":"a-b","agentbox.profile":"default"}}}]`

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
