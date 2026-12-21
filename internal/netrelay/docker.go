package netrelay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/platform"
)

// DockerBin names the docker CLI; tests may point it elsewhere.
var DockerBin = "docker"

// Labels on helper containers. LabelRelay carries the target container ID,
// LabelOwner the launcher's Owner (default: the host process ID).
const (
	LabelRelay = "agentbox.relay"
	LabelOwner = "agentbox.relay.owner"
)

// ErrNotRunning reports a target container that is not running.
var ErrNotRunning = errors.New("netrelay: target container is not running")

// State identifies one run of a container: a restart changes StartedAt
// and Pid, and with them the network namespace.
type State struct {
	ID          string
	Running     bool
	Pid         int
	StartedAt   string
	NetworkMode string
	ports       map[string][]portBinding
}

type portBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// Same reports whether two states describe the same running instance.
func (s State) Same(o State) bool {
	return s.ID == o.ID && s.Running && o.Running && s.Pid == o.Pid && s.StartedAt == o.StartedAt
}

func docker(ctx context.Context, args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, DockerBin, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("docker %s: %s", args[0], msg)
	}
	return out, nil
}

// Inspect reads the state of a local container by name or ID.
func Inspect(ctx context.Context, container string) (State, error) {
	out, err := docker(ctx, "inspect", "--type", "container", "--", container)
	if err != nil {
		return State{}, err
	}
	var v []struct {
		ID    string `json:"Id"`
		State struct {
			Running   bool
			Pid       int
			StartedAt string
		}
		HostConfig struct {
			NetworkMode string
		}
		NetworkSettings struct {
			Ports map[string][]portBinding
		}
	}
	if err := json.Unmarshal(out, &v); err != nil || len(v) != 1 {
		return State{}, fmt.Errorf("docker inspect %s: unexpected output", container)
	}
	i := v[0]
	return State{ID: i.ID, Running: i.State.Running, Pid: i.State.Pid, StartedAt: i.State.StartedAt,
		NetworkMode: i.HostConfig.NetworkMode, ports: i.NetworkSettings.Ports}, nil
}

// PublishedAddr returns a host address that reaches TCP port of container
// when the port is published on a loopback or wildcard host address of a
// local daemon. Only usable for dials, and only for services listening on
// the container's own interfaces: a service bound to the container's
// 127.0.0.1 is not reachable through a published port.
func PublishedAddr(ctx context.Context, container string, port uint32) (string, bool, error) {
	st, err := Inspect(ctx, container)
	if err != nil {
		return "", false, err
	}
	if !st.Running {
		return "", false, ErrNotRunning
	}
	endpoint, err := platform.DockerEndpoint(DockerBin)
	if err != nil {
		return "", false, err
	}
	if !strings.HasPrefix(endpoint, "unix://") && !strings.HasPrefix(endpoint, "npipe://") {
		return "", false, nil
	}
	return publishedAddr(st.ports, port)
}

func publishedAddr(ports map[string][]portBinding, port uint32) (string, bool, error) {
	var v6 string
	for _, b := range ports[strconv.FormatUint(uint64(port), 10)+"/tcp"] {
		p, err := strconv.ParseUint(b.HostPort, 10, 16)
		if err != nil || p == 0 {
			continue
		}
		hp := strconv.FormatUint(p, 10)
		switch b.HostIP {
		case "", "0.0.0.0", "127.0.0.1":
			return net.JoinHostPort("127.0.0.1", hp), true, nil
		case "::", "::1":
			if v6 == "" {
				v6 = net.JoinHostPort("::1", hp)
			}
		}
	}
	return v6, v6 != "", nil
}

// Helper is a relay helper container found by its label.
type Helper struct {
	ID      string
	Name    string
	Target  string // LabelRelay: target container ID
	Owner   string // LabelOwner
	Running bool
}

// ListHelpers lists relay helper containers in any state, for reapers to
// compare against live owners.
func ListHelpers(ctx context.Context) ([]Helper, error) {
	out, err := docker(ctx, "ps", "-a", "--no-trunc", "--filter", "label="+LabelRelay,
		"--format", `{{.ID}}	{{.Names}}	{{.Label "`+LabelRelay+`"}}	{{.Label "`+LabelOwner+`"}}	{{.State}}`)
	if err != nil {
		return nil, err
	}
	var hs []Helper
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Split(sc.Text(), "\t")
		if len(f) != 5 {
			continue
		}
		hs = append(hs, Helper{ID: f[0], Name: f[1], Target: f[2], Owner: f[3], Running: f[4] == "running"})
	}
	return hs, nil
}

// RemoveHelpers force-removes helper containers by ID. Containers already
// gone are not an error.
func RemoveHelpers(ctx context.Context, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	var errs []error
	for _, id := range ids {
		if _, err := docker(ctx, "rm", "-f", "--", id); err != nil && !strings.Contains(err.Error(), "No such container") {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Watch reports lifecycle events (start, die, destroy) of a local
// container from since onward, one value per event. The channel is closed
// when ctx ends or the event stream fails; a caller that still needs the
// target should then verify its State before trusting it. Events are hints:
// compare Inspect results to tell a restart from a replayed event.
func Watch(ctx context.Context, container string, since time.Time) <-chan struct{} {
	ch := make(chan struct{}, 1)
	cmd := exec.CommandContext(ctx, DockerBin, "events",
		"--since", fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()),
		"--filter", "type=container", "--filter", "container="+container,
		"--filter", "event=start", "--filter", "event=die", "--filter", "event=destroy",
		"--format", "{{.Action}}")
	out, err := cmd.StdoutPipe()
	if err != nil {
		close(ch)
		return ch
	}
	if err := cmd.Start(); err != nil {
		close(ch)
		return ch
	}
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
		cmd.Process.Kill()
		cmd.Wait()
	}()
	return ch
}
