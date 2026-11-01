//go:build darwin || linux

package platform

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func modeDocker(t *testing.T, options, endpoint string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "docker")
	script := fmt.Sprintf(`#!/bin/sh
echo call >> '%s.calls'
case "$1" in
info) printf '%%s\n' '%s';;
context) if [ "$2" = show ]; then echo test; else printf '%%s\n' '"%s"'; fi;;
esac
`, path, options, endpoint)
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDockerModeRootfulAndCached(t *testing.T) {
	for _, options := range []string{`[]`, `["name=seccomp,profile=builtin","name=cgroupns"]`} {
		binary := modeDocker(t, options, "")
		for range 3 {
			if got, err := DockerRootless(binary); err != nil || got {
				t.Fatalf("mode = %v, %v", got, err)
			}
		}
		calls, _ := os.ReadFile(binary + ".calls")
		if strings.Count(string(calls), "call") != 1 {
			t.Fatalf("probe not cached: %s", calls)
		}
	}
}

func TestDockerModeRootlessOwnershipAndContext(t *testing.T) {
	// t.TempDir() on macOS exceeds the 104-byte unix socket path limit.
	dir, err := os.MkdirTemp("/tmp", "abx-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, mode := range []string{"host", "context"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("DOCKER_CONTEXT", "")
			t.Setenv("DOCKER_HOST", "")
			if mode == "host" {
				t.Setenv("DOCKER_HOST", "unix://"+socket)
			} else {
				t.Setenv("DOCKER_CONTEXT", "test")
				t.Setenv("DOCKER_HOST", "tcp://ignored")
			}
			binary := modeDocker(t, `["name=rootless"]`, "unix://"+socket)
			got, err := ContainerUserForDocker(binary)
			if got != "0:0" || err != nil {
				t.Fatalf("user = %q, %v", got, err)
			}
		})
	}
}

func TestDockerModeFailsClosed(t *testing.T) {
	for _, tc := range []struct{ options, endpoint string }{
		{"not-json", ""}, {"null", ""}, {`["name=rootless"]`, "tcp://localhost:2375"}, {`["name=rootless"]`, "ssh://host"}, {`["name=rootless"]`, "unix:///missing/docker.sock"},
	} {
		t.Run(tc.options+tc.endpoint, func(t *testing.T) {
			t.Setenv("DOCKER_HOST", tc.endpoint)
			t.Setenv("DOCKER_CONTEXT", "")
			binary := modeDocker(t, tc.options, tc.endpoint)
			if _, err := DockerRootless(binary); err == nil {
				t.Fatal("accepted unknown or non-owned daemon")
			}
		})
	}
	regular := filepath.Join(t.TempDir(), "not-socket")
	os.WriteFile(regular, nil, 0600)
	t.Setenv("DOCKER_HOST", "unix://"+regular)
	t.Setenv("DOCKER_CONTEXT", "")
	if _, err := DockerRootless(modeDocker(t, `["name=rootless"]`, "")); err == nil {
		t.Fatal("accepted regular file")
	}
}

func TestDockerModeConcurrentProbe(t *testing.T) {
	binary := modeDocker(t, `[]`, "")
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { DockerRootless(binary) })
	}
	wg.Wait()
	calls, _ := os.ReadFile(binary + ".calls")
	if strings.Count(string(calls), "call") != 1 {
		t.Fatalf("probe not serialized: %s", calls)
	}
}

// A remote user's daemon may report rootless too; mode alone is insufficient.
func TestDockerModeRejectsSocketOwnedByOtherUID(t *testing.T) {
	old := rootlessSocketStat
	t.Cleanup(func() { rootlessSocketStat = old })
	fi, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rootlessSocketStat = func(string) (os.FileInfo, error) { return foreignSocket{fi}, nil }
	t.Setenv("DOCKER_HOST", "unix:///run/foreign/docker.sock")
	t.Setenv("DOCKER_CONTEXT", "")
	if _, err := DockerRootless(modeDocker(t, `["name=rootless"]`, "")); err == nil || !strings.Contains(err.Error(), "current user") {
		t.Fatalf("foreign daemon error = %v", err)
	}
}

type foreignSocket struct{ os.FileInfo }

func (foreignSocket) Mode() os.FileMode { return os.ModeSocket | 0600 }
func (foreignSocket) Sys() any          { return &syscall.Stat_t{Uid: uint32(os.Getuid() + 1)} }
