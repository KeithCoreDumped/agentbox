//go:build linux || darwin

package linkagent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/paths"
)

// One host interpreter install at a time per user; others queue.
var pythonSlot = make(chan struct{}, 1)

// pythonOutputLimit bounds output forwarded to the container; uv keeps running.
var pythonOutputLimit = 1 << 20

// pythonWorkDir is a fixed empty cwd: never the workspace, whose uv.toml and
// pyproject.toml are container-writable and could select another mirror.
var pythonWorkDir = func() string { return filepath.Join(paths.StateDir(), "linkagent", "python-install") }

var pythonKillGrace = 5 * time.Second

var errPythonClientGone = errors.New("requesting container disconnected; host uv process group terminated")

var activePython = struct {
	sync.Mutex
	pgids map[int]bool
}{pgids: map[int]bool{}}

// killPythonInstalls ends running installs when the agent itself exits.
func killPythonInstalls() {
	activePython.Lock()
	defer activePython.Unlock()
	for pgid := range activePython.pgids {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
}

// runPythonInstall admits, queues and runs one request. gone closes when the
// requesting connection ends; emit is only called from this goroutine.
func runPythonInstall(p PythonConfig, q PythonRequest, gone <-chan struct{}, emit func(PythonEvent) error) (int, error) {
	if err := ValidatePythonRequest(q); err != nil {
		return 2, err
	}
	if err := CheckPythonConfig(p); err != nil {
		return 1, err
	}
	select {
	case pythonSlot <- struct{}{}:
	default:
		if emit(PythonEvent{Stream: 2, Data: []byte("agentbox: waiting for another host interpreter install to finish\n")}) != nil {
			return 1, errPythonClientGone
		}
		select {
		case pythonSlot <- struct{}{}:
		case <-gone:
			return 1, errPythonClientGone
		}
	}
	defer func() { <-pythonSlot }()
	dir := pythonWorkDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 1, err
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
		return 1, fmt.Errorf("interpreter install working directory %s must be an empty directory", dir)
	}
	cmd := exec.Command(p.UV, append([]string{"python", q.Op}, q.Versions...)...)
	cmd.Dir = dir
	cmd.Env = installEnv(p)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 1, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return 1, err
	}
	if err = emit(PythonEvent{Stream: 2, Data: []byte(fmt.Sprintf("agentbox: running host uv python %s into %s\n", q.Op, p.Dir))}); err != nil {
		return 1, errPythonClientGone
	}
	if err = cmd.Start(); err != nil {
		return 1, fmt.Errorf("cannot start host uv: %w", err)
	}
	pgid := cmd.Process.Pid
	activePython.Lock()
	activePython.pgids[pgid] = true
	activePython.Unlock()
	defer func() {
		activePython.Lock()
		delete(activePython.pgids, pgid)
		activePython.Unlock()
	}()

	events := make(chan PythonEvent, 16)
	var readers sync.WaitGroup
	read := func(stream int, r io.Reader) {
		defer readers.Done()
		buf := make([]byte, 32<<10)
		for {
			n, e := r.Read(buf)
			if n > 0 {
				events <- PythonEvent{Stream: stream, Data: append([]byte(nil), buf[:n]...)}
			}
			if e != nil {
				return
			}
		}
	}
	readers.Add(2)
	go read(1, stdout)
	go read(2, stderr)
	go func() { readers.Wait(); close(events) }()

	var escalate *time.Timer
	clientGone := false
	terminate := func() {
		if clientGone {
			return
		}
		clientGone = true
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		escalate = time.AfterFunc(pythonKillGrace, func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	}
	sent, truncated := 0, false
	for events != nil {
		select {
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if clientGone || truncated {
				continue // keep draining so uv never blocks on a full pipe
			}
			if sent+len(ev.Data) > pythonOutputLimit {
				ev.Data = ev.Data[:pythonOutputLimit-sent]
				truncated = true
			}
			sent += len(ev.Data)
			if len(ev.Data) > 0 && emit(ev) != nil {
				terminate()
				continue
			}
			if truncated && emit(PythonEvent{Stream: 2, Data: []byte("\nagentbox: host uv output truncated after 1 MiB\n")}) != nil {
				terminate()
			}
		case <-gone:
			terminate()
			gone = nil
		}
	}
	werr := cmd.Wait()
	if escalate != nil {
		escalate.Stop()
	}
	exit := 0
	var exitErr *exec.ExitError
	if errors.As(werr, &exitErr) {
		exit = exitErr.ExitCode()
		if st, ok := exitErr.Sys().(syscall.WaitStatus); ok && st.Signaled() {
			exit = 128 + int(st.Signal())
		}
	} else if werr != nil {
		return 1, werr
	}
	if clientGone {
		return exit, errPythonClientGone
	}
	return exit, nil
}
