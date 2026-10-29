//go:build linux || darwin

package linkagent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// pythonFixture returns an admissible config whose uv is script.
func pythonFixture(t *testing.T, script string) PythonConfig {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	py := filepath.Join(dir, "python")
	os.Mkdir(py, 0o755)
	uv := filepath.Join(dir, "uv")
	if err := os.WriteFile(uv, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return PythonConfig{Dir: py, HostDir: py, UV: uv, Env: []string{"HTTPS_PROXY=http://proxy:3128"}}
}

type collected struct{ stdout, stderr bytes.Buffer }

func (c *collected) emit(ev PythonEvent) error {
	if ev.Stream == 1 {
		c.stdout.Write(ev.Data)
	} else {
		c.stderr.Write(ev.Data)
	}
	return nil
}

func TestPythonInstallRunsHostUVInFixedEmptyDirectory(t *testing.T) {
	p := pythonFixture(t, `echo "args=$*"; echo "cwd=$(pwd)"; env | sort; echo installing >&2; exit 3`)
	var out collected
	exit, err := runPythonInstall(p, PythonRequest{Op: "install", Versions: []string{"3.12", "cpython-3.13.1"}}, nil, out.emit)
	if err != nil || exit != 3 {
		t.Fatal(exit, err)
	}
	s := out.stdout.String()
	cwd, _ := filepath.EvalSymlinks(pythonWorkDir())
	if !strings.Contains(s, "args=python install 3.12 cpython-3.13.1\n") || !strings.Contains(s, "UV_PYTHON_INSTALL_DIR="+p.Dir+"\n") ||
		!strings.Contains(s, "HTTPS_PROXY=http://proxy:3128\n") || strings.Contains(s, "XDG_STATE_HOME") {
		t.Fatalf("stdout:\n%s", s)
	}
	if got := strings.TrimPrefix(strings.Split(strings.SplitN(s, "cwd=", 2)[1], "\n")[0], ""); got != cwd && got != pythonWorkDir() {
		t.Fatalf("cwd %q, want %q", got, cwd)
	}
	if !strings.Contains(out.stderr.String(), "installing\n") {
		t.Fatalf("stderr %q", out.stderr.String())
	}
	// A non-empty working directory is refused rather than used.
	os.WriteFile(filepath.Join(pythonWorkDir(), "uv.toml"), []byte("x"), 0o600)
	if _, err = runPythonInstall(p, PythonRequest{Op: "install", Versions: []string{"3.12"}}, nil, out.emit); err == nil {
		t.Fatal("non-empty cwd accepted")
	}
}

func TestPythonInstallRejectsBeforeRunning(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	p := pythonFixture(t, "touch "+marker)
	var out collected
	for _, c := range []struct {
		p PythonConfig
		q PythonRequest
	}{
		{p, PythonRequest{Op: "install"}},
		{p, PythonRequest{Op: "install", Versions: []string{"--force"}}},
		{p, PythonRequest{Op: "uninstall", Versions: []string{"3.12"}}},
		{PythonConfig{Dir: p.Dir, HostDir: "/changed", UV: p.UV}, PythonRequest{Op: "install", Versions: []string{"3.12"}}},
		{PythonConfig{HostDir: p.Dir, UV: p.UV}, PythonRequest{Op: "install", Versions: []string{"3.12"}}},
	} {
		if _, err := runPythonInstall(c.p, c.q, nil, out.emit); err == nil {
			t.Fatalf("accepted %+v %+v", c.p, c.q)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("host uv ran for a rejected request")
	}
}

func TestPythonInstallQueuesAndAbandonsQueuedRequest(t *testing.T) {
	p := pythonFixture(t, "echo done")
	pythonSlot <- struct{}{} // another install is running
	gone := make(chan struct{})
	result := make(chan error, 1)
	waiting := make(chan struct{}, 1)
	go func() {
		_, err := runPythonInstall(p, PythonRequest{Op: "install", Versions: []string{"3.12"}}, gone, func(ev PythonEvent) error {
			if strings.Contains(string(ev.Data), "waiting") {
				waiting <- struct{}{}
			}
			return nil
		})
		result <- err
	}()
	<-waiting
	close(gone)
	if err := <-result; !errors.Is(err, errPythonClientGone) {
		t.Fatal(err)
	}
	var out collected
	done := make(chan struct{})
	go func() {
		defer close(done)
		if exit, err := runPythonInstall(p, PythonRequest{Op: "upgrade", Versions: []string{"3.12"}}, nil, out.emit); err != nil || exit != 0 {
			t.Error(exit, err)
		}
	}()
	select {
	case <-done:
		t.Fatal("second install did not wait")
	case <-time.After(200 * time.Millisecond):
	}
	<-pythonSlot
	<-done
	if !strings.Contains(out.stdout.String(), "done") {
		t.Fatal(out.stdout.String())
	}
}

func TestPythonInstallDisconnectKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pids := filepath.Join(dir, "pids")
	p := pythonFixture(t, `sleep 300 & echo $! > `+pids+`.child; echo $$ > `+pids+`; echo started; wait`)
	old := pythonKillGrace
	pythonKillGrace = 100 * time.Millisecond
	t.Cleanup(func() { pythonKillGrace = old })
	gone := make(chan struct{})
	started := make(chan struct{}, 1)
	result := make(chan error, 1)
	go func() {
		_, err := runPythonInstall(p, PythonRequest{Op: "install", Versions: []string{"3.12"}}, gone, func(ev PythonEvent) error {
			if strings.Contains(string(ev.Data), "started") {
				started <- struct{}{}
			}
			return nil
		})
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("fixture did not start")
	}
	close(gone)
	select {
	case err := <-result:
		if !errors.Is(err, errPythonClientGone) {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("install survived disconnect")
	}
	for _, f := range []string{pids, pids + ".child"} {
		b, _ := os.ReadFile(f)
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		if pid <= 0 {
			t.Fatal("missing pid", f)
		}
		deadline := time.Now().Add(5 * time.Second)
		for alive(pid) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if alive(pid) {
			t.Fatalf("process %d of the uv group survived", pid)
		}
	}
}

// alive treats a zombie as dead: without an init process (tests in a minimal
// container), killed orphans are never reaped.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	if i := strings.LastIndexByte(string(b), ')'); i >= 0 && i+2 < len(b) {
		return b[i+2] != 'Z'
	}
	return true
}

func TestPythonInstallTruncatesForwardedOutput(t *testing.T) {
	p := pythonFixture(t, `i=0; while [ $i -lt 200 ]; do echo 0123456789; i=$((i+1)); done; echo tail >&2; exit 0`)
	old := pythonOutputLimit
	pythonOutputLimit = 100
	t.Cleanup(func() { pythonOutputLimit = old })
	var out collected
	var forwarded int
	exit, err := runPythonInstall(p, PythonRequest{Op: "install", Versions: []string{"3.12"}}, nil, func(ev PythonEvent) error {
		if !strings.Contains(string(ev.Data), "agentbox:") {
			forwarded += len(ev.Data)
		}
		return out.emit(ev)
	})
	if err != nil || exit != 0 {
		t.Fatal(exit, err)
	}
	if forwarded > 100 || !strings.Contains(out.stderr.String(), "truncated after 1 MiB") {
		t.Fatalf("forwarded %d bytes; stderr %q", forwarded, out.stderr.String())
	}
}
