package platform

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// Docker daemon identity is stable for one CLI process. Cache errors too: a
// failed probe must never silently select the rootful UID mapping.
var daemonModes sync.Map

var rootlessSocketStat = os.Stat

type daemonMode struct {
	rootless bool
	err      error
	once     sync.Once
}

func DockerRootless(binary string) (bool, error) {
	resolved, err := exec.LookPath(binary)
	if err != nil {
		return false, fmt.Errorf("docker daemon mode: %w", err)
	}
	binary = resolved
	v, _ := daemonModes.LoadOrStore(binary, &daemonMode{})
	m := v.(*daemonMode)
	m.once.Do(func() { m.rootless, m.err = probeDaemon(binary) })
	return m.rootless, m.err
}

func dockerOutput(binary string, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.Command(binary, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("docker daemon mode: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// DockerEndpoint resolves the daemon endpoint the docker CLI binary uses:
// DOCKER_HOST unless DOCKER_CONTEXT is set, otherwise the endpoint of the
// current (or DOCKER_CONTEXT) context, for example unix:///var/run/docker.sock.
func DockerEndpoint(binary string) (string, error) {
	resolved, err := exec.LookPath(binary)
	if err != nil {
		return "", fmt.Errorf("docker endpoint: %w", err)
	}
	return dockerEndpoint(resolved)
}

func dockerEndpoint(binary string) (string, error) {
	endpoint := ""
	// DOCKER_CONTEXT takes precedence over DOCKER_HOST, as in the Docker CLI.
	if os.Getenv("DOCKER_CONTEXT") == "" {
		endpoint = os.Getenv("DOCKER_HOST")
	}
	if endpoint == "" {
		context := os.Getenv("DOCKER_CONTEXT")
		if context == "" {
			out, err := dockerOutput(binary, "context", "show")
			if err != nil {
				return "", err
			}
			context = strings.TrimSpace(string(out))
		}
		out, err := dockerOutput(binary, "context", "inspect", context, "--format", "{{json .Endpoints.docker.Host}}")
		if err != nil {
			return "", err
		}
		if err := json.Unmarshal(out, &endpoint); err != nil {
			return "", fmt.Errorf("docker daemon mode: invalid context endpoint: %w", err)
		}
	}
	return endpoint, nil
}

func probeDaemon(binary string) (bool, error) {
	out, err := dockerOutput(binary, "info", "--format", "{{json .SecurityOptions}}")
	if err != nil {
		return false, err
	}
	var options []string
	if err := json.Unmarshal(out, &options); err != nil || options == nil {
		return false, fmt.Errorf("docker daemon mode: cannot determine SecurityOptions from docker info")
	}
	rootless := false
	for _, option := range options {
		if option == "name=rootless" {
			rootless = true
		}
	}
	if !rootless {
		return false, nil
	}
	endpoint, err := dockerEndpoint(binary)
	if err != nil {
		return false, err
	}
	if !strings.HasPrefix(endpoint, "unix:///") {
		return false, fmt.Errorf("rootless daemon does not belong to current user: only a local, user-owned unix socket is supported")
	}
	fi, err := rootlessSocketStat(strings.TrimPrefix(endpoint, "unix://"))
	if err != nil {
		return false, fmt.Errorf("rootless daemon socket: %w", err)
	}
	if fi.Mode()&os.ModeSocket == 0 || !OwnedByCurrentUser(fi) {
		return false, fmt.Errorf("rootless daemon does not belong to current user: socket must be owned by current uid")
	}
	return true, nil
}

func ContainerUser() (string, error) { return ContainerUserForDocker("docker") }

// ContainerUserForDocker permits callers with a configured Docker executable
// to use the same daemon probe and UID mapping as the default CLI.
func ContainerUserForDocker(binary string) (string, error) {
	rootless, err := DockerRootless(binary)
	if err != nil {
		return "", err
	}
	if rootless {
		return "0:0", nil
	}
	return hostContainerUser(), nil
}
