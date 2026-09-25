//go:build darwin || linux

package container

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// fakeReaper records spawn requests instead of exec'ing a detached
// process — os.Executable under `go test` is the test binary, and
// spawning it would recurse through the suite. The mutex keeps the
// race detector happy: real exclusion comes from the provisioning
// flock, which the detector cannot observe.
func fakeReaper(t *testing.T) *[]string {
	t.Helper()
	var mu sync.Mutex
	var spawned []string
	old := spawnReaper
	spawnReaper = func(name string, _ *os.File) error {
		mu.Lock()
		spawned = append(spawned, name)
		mu.Unlock()
		return nil
	}
	t.Cleanup(func() { spawnReaper = old })
	return &spawned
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
	fakeReaper(t)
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
		"-v " + paths.RunDir(name) + ":" + paths.GuestRunDir,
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

// TestRunImagePassthrough covers the version-probe run (design 01 §8):
// `docker run --rm` forwards the in-container command's stdout and exit
// code untouched.
func TestRunImagePassthrough(t *testing.T) {
	dir := t.TempDir()
	stub := `#!/bin/sh
if [ "$1" = "run" ]; then
  echo "$@" > "` + dir + `/runargs"
  echo "2.0.5 (Claude Code)"
  exit 7
fi
exit 0
`
	fakeDocker(t, stub)

	var stdout bytes.Buffer
	code, err := RunImage("img:tag", []string{"/usr/local/bin/claude", "--version"}, &stdout, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if code != 7 {
		t.Fatalf("exit code = %d, want 7", code)
	}
	if !strings.Contains(stdout.String(), "2.0.5") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	runArgs, err := os.ReadFile(filepath.Join(dir, "runargs"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "run --rm img:tag /usr/local/bin/claude --version"; strings.TrimSpace(string(runArgs)) != want {
		t.Fatalf("docker args = %q, want %q", runArgs, want)
	}
}

// TestRunImageDockerFailureIsError: docker run's own 125/126/127 exit
// with docker-flavored stderr must surface as an error — the in-image
// command never ran (design 03 §3) — not as the CLI's exit code.
func TestRunImageDockerFailureIsError(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
if [ "$1" = "run" ]; then
  echo "docker: Error response from daemon: daemon is gone" >&2
  exit 125
fi
exit 0
`)
	code, err := RunImage("img:tag", []string{"claude", "--version"}, io.Discard, io.Discard)
	if err == nil {
		t.Fatalf("RunImage = %d, nil; want docker error", code)
	}
	if !strings.Contains(err.Error(), "Error response from daemon") {
		t.Fatalf("err = %v", err)
	}
}

// TestRunImageCLIExitForwarded: a non-docker-flavored 125 belongs to the
// in-image command and forwards as its exit code.
func TestRunImageCLIExitForwarded(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
if [ "$1" = "run" ]; then
  echo "claude: something failed" >&2
  exit 125
fi
exit 0
`)
	code, err := RunImage("img:tag", []string{"claude", "--version"}, io.Discard, io.Discard)
	if err != nil || code != 125 {
		t.Fatalf("RunImage = %d, %v; want 125, nil", code, err)
	}
}

func TestImageAuxProtocol(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
if [ "$1" = "run" ]; then
  echo 2
  exit 0
fi
exit 0
`)
	v, err := ImageAuxProtocol("img:tag")
	if err != nil || v != 2 {
		t.Fatalf("ImageAuxProtocol = %d, %v", v, err)
	}
}

func TestImageAuxProtocolUnsupported(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
if [ "$1" = "run" ]; then
  echo "agentbox-exec: usage: ..." >&2
  exit 90
fi
exit 0
`)
	v, err := ImageAuxProtocol("img:tag")
	if err != nil || v != 0 {
		t.Fatalf("unsupported wrapper: %d, %v", v, err)
	}
}

// TestExecAuxProtocol probes the running container, not the image tag:
// a stale container keeps its old wrapper after an image retag.
func TestExecAuxProtocol(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
if [ "$1" = "exec" ] && [ "$2" = "c1" ] && [ "$4" = "--aux-protocol" ]; then
  echo 2
  exit 0
fi
exit 1
`)
	v, err := ExecAuxProtocol("c1")
	if err != nil || v != 2 {
		t.Fatalf("ExecAuxProtocol = %d, %v", v, err)
	}
}

// TestExecAuxProtocolDockerFailure: only the wrapper's usage exit means
// "old wrapper"; a docker failure (e.g. container not running) is an
// error, never mistaken for protocol 0.
func TestExecAuxProtocolDockerFailure(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
echo "Error response from daemon: container c1 is not running" >&2
exit 1
`)
	if v, err := ExecAuxProtocol("c1"); err == nil {
		t.Fatalf("ExecAuxProtocol = %d, nil; want error", v)
	}
}

// TestEnsureConcurrentCreatesOnce is the dev-order-7 concurrency check:
// parallel first-time sessions for one workspace must produce exactly
// one docker create, serialized by the provisioning flock.
func TestEnsureConcurrentCreatesOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	name := workspace.ContainerName(root, "default")
	fakeDocker(t, ensureStub(ensureInspectJSON(name, id, root)))

	const n = 8
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			_, _, err := Ensure(root, "default", "ghcr.io/keithcoredumped/agentbox-base:dev", io.Discard)
			errs <- err
		}()
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("Ensure: %v", err)
		}
	}

	calls, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(calls), "create "); got != 1 {
		t.Fatalf("docker create ran %d times under concurrency, want 1:\n%s", got, calls)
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
		"-v /host/run/proj-managed-abc:" + paths.GuestRunDir,
		"img:tag sleep infinity",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("createArgs missing %q:\n%s", want, joined)
		}
	}
}
