package netrelay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
)

// Method is how a relay enters the target's network namespace.
type Method int

const (
	// MethodExec runs agentbox-exec --netns-relay in a workspace via docker exec.
	MethodExec Method = iota + 1
	// MethodNsenter runs the host agentbox __netns-relay under nsenter
	// (rootless Docker on Linux).
	MethodNsenter
	// MethodHelper runs agentbox-exec --netns-relay in a helper container
	// sharing the target's network (docker run --network container:<id>).
	MethodHelper
)

func (m Method) String() string {
	switch m {
	case MethodExec:
		return "exec"
	case MethodNsenter:
		return "nsenter"
	case MethodHelper:
		return "helper"
	}
	return "unknown"
}

// GuestExecBin is agentbox-exec inside agentbox images (container.GuestExecBin).
const GuestExecBin = "/usr/local/bin/agentbox-exec"

// HelperImage is the base image of this agentbox version, whose
// agentbox-exec serves the helper relay.
func HelperImage() string { return config.Default().Image.Tag }

// Launcher starts relays for one local container.
type Launcher struct {
	Container string // target container name or ID
	Method    Method
	// Fallback lets MethodNsenter fall back to MethodHelper when nsenter
	// is missing or cannot enter the target's namespaces.
	Fallback bool

	HelperImage string // image for MethodHelper; must contain agentbox-exec
	// HelperEntrypoint overrides GuestExecBin; HelperArgs are extra docker
	// run options. Both exist for tests that mount a freshly built binary.
	HelperEntrypoint string
	HelperArgs       []string
	// Owner labels helper containers (LabelOwner); default is this
	// process's ID.
	Owner string
	// Self is the host agentbox executable for MethodNsenter; default
	// os.Executable().
	Self string
}

// Select picks the launch method: docker exec for an agentbox workspace,
// nsenter on a rootless Linux daemon when nsenter exists (falling back to a
// helper container), otherwise a helper container from helperImage.
func Select(ctx context.Context, container string, workspace bool, helperImage string) (*Launcher, error) {
	l := &Launcher{Container: container, HelperImage: helperImage}
	switch {
	case workspace:
		l.Method = MethodExec
	case nsenterUsable():
		// A failed probe falls through to the helper, which works on any
		// local daemon.
		if rootless, err := platform.DockerRootless(DockerBin); err == nil && rootless {
			l.Method, l.Fallback = MethodNsenter, true
			break
		}
		l.Method = MethodHelper
	default:
		l.Method = MethodHelper
	}
	if l.Method != MethodExec && l.HelperImage == "" && (l.Method == MethodHelper || l.Fallback) {
		return nil, errors.New("netrelay: no helper image")
	}
	return l, nil
}

// Start launches a relay and returns its session and the target state it
// was started against.
func (l *Launcher) Start(ctx context.Context, idle time.Duration) (*Session, State, error) {
	st, err := Inspect(ctx, l.Container)
	if err != nil {
		return nil, State{}, err
	}
	if !st.Running {
		return nil, st, ErrNotRunning
	}
	switch l.Method {
	case MethodExec:
		s, err := startProcess(ctx, exec.Command(DockerBin, "exec", "-i", "-u", "0", st.ID, GuestExecBin, GuestFlag), idle)
		return s, st, err
	case MethodHelper:
		s, err := l.startHelper(ctx, st, idle)
		return s, st, err
	case MethodNsenter:
		s, st2, err := l.startNsenter(ctx, st, idle)
		if errors.Is(err, errTargetChanged) {
			// The target restarted or its PID was reused during launch;
			// one retry against the new state.
			if st, err = Inspect(ctx, l.Container); err == nil {
				if !st.Running {
					return nil, st, ErrNotRunning
				}
				s, st2, err = l.startNsenter(ctx, st, idle)
			}
		}
		var unusable *nsenterError
		if err != nil && l.Fallback && errors.As(err, &unusable) {
			s, err = l.startHelper(ctx, st, idle)
			return s, st, err
		}
		return s, st2, err
	}
	return nil, st, fmt.Errorf("netrelay: unknown launch method %d", l.Method)
}

var errTargetChanged = errors.New("netrelay: target changed during relay launch")

// nsenterError marks nsenter as unusable for this target, which allows
// the helper fallback.
type nsenterError struct{ err error }

func (e *nsenterError) Error() string { return "netrelay: nsenter: " + e.err.Error() }
func (e *nsenterError) Unwrap() error { return e.err }

func (l *Launcher) startHelper(ctx context.Context, st State, idle time.Duration) (*Session, error) {
	if l.HelperImage == "" {
		return nil, errors.New("netrelay: no helper image")
	}
	owner := l.Owner
	if owner == "" {
		owner = strconv.Itoa(os.Getpid())
	}
	entry := l.HelperEntrypoint
	if entry == "" {
		entry = GuestExecBin
	}
	args := []string{"run", "--rm", "-i", "--network", "container:" + st.ID,
		"--label", LabelRelay + "=" + st.ID, "--label", LabelOwner + "=" + owner,
		"--log-driver", "none", "-u", "0:0", "--entrypoint", entry}
	args = append(args, l.HelperArgs...)
	args = append(args, l.HelperImage, GuestFlag)
	return startProcess(ctx, exec.Command(DockerBin, args...), idle)
}

// process is a relay child: stdin/stdout carry the stream.
type process struct {
	cmd    *exec.Cmd
	stdin  *os.File
	stdout *os.File
	stderr *tail
	exited chan struct{}
	once   sync.Once
}

func (p *process) Read(b []byte) (int, error)  { return p.stdout.Read(b) }
func (p *process) Write(b []byte) (int, error) { return p.stdin.Write(b) }

// Close ends input, which makes the relay exit; a relay still running
// after a grace period is killed. It does not wait.
func (p *process) Close() error {
	p.once.Do(func() {
		p.stdin.Close()
		p.stdout.Close()
		go func() {
			select {
			case <-p.exited:
			case <-time.After(10 * time.Second):
				p.cmd.Process.Kill()
			}
		}()
	})
	return nil
}

// tail keeps the last few KiB of stderr for error messages.
type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, b...)
	if len(t.b) > 4096 {
		t.b = t.b[len(t.b)-4096:]
	}
	return len(b), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.b))
}

// startProcess runs cmd with pipes the session owns, so the relay's output
// is not cut off by Wait, and waits for the relay's greeting.
func startProcess(ctx context.Context, cmd *exec.Cmd, idle time.Duration) (*Session, error) {
	s, _, err := startProcessPID(ctx, cmd, idle)
	return s, err
}

func startProcessPID(ctx context.Context, cmd *exec.Cmd, idle time.Duration) (*Session, *process, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, nil, err
	}
	p := &process{cmd: cmd, stdin: inW, stdout: outR, stderr: &tail{}, exited: make(chan struct{})}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, p.stderr
	err = cmd.Start()
	inR.Close()
	outW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		return nil, nil, err
	}
	go func() {
		cmd.Wait()
		close(p.exited)
	}()
	s, err := NewSession(ctx, p, idle)
	if err != nil {
		return nil, nil, p.failure(ctx, err)
	}
	return s, p, nil
}

// failure explains a relay that ended before its greeting.
func (p *process) failure(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		p.cmd.Process.Kill()
		return ctx.Err()
	}
	select {
	case <-p.exited:
	case <-time.After(5 * time.Second):
		p.cmd.Process.Kill()
		<-p.exited
	}
	msg, _, _ := strings.Cut(p.stderr.String(), "\n")
	code := p.cmd.ProcessState.ExitCode()
	if code == 125 && strings.Contains(msg, "non running container") {
		return fmt.Errorf("%w: %s", ErrNotRunning, msg)
	}
	if msg == "" {
		msg = err.Error()
	}
	return fmt.Errorf("netrelay: relay failed to start (%s, exit %d): %s", p.cmd.Args[0], code, msg)
}

var _ io.ReadWriteCloser = (*process)(nil)
