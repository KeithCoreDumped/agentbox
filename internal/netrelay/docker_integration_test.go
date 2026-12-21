//go:build linux || darwin

package netrelay

// Docker integration tests, gated by ABX_DOCKER_TEST=1:
//
//	ABX_DOCKER_TEST=1 go test -count=1 -run '^TestDocker' -v ./internal/netrelay/
//
// The helper image's agentbox-exec predates --netns-relay, so helper
// containers run a relay built from this checkout, bind-mounted at /relay
// and used as the entrypoint (test-only HelperEntrypoint/HelperArgs).
// ABX_RELAY_BIN names a prebuilt linux agentbox-exec (make build-exec);
// otherwise the test builds one for the daemon's architecture.
// ABX_RELAY_IMAGE overrides the helper image. Containers are named abx-test-*
// with label agentbox.experiment=261221 and removed afterwards.
//
// The nsenter path needs rootless Docker on Linux and also
// ABX_NSENTER_TEST=1.

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	testLabel    = "agentbox.experiment=261221"
	defaultImage = "ghcr.io/keithcoredumped/agentbox-base:e2-r15"
	targetImage  = "alpine:3.20"
	// The target serves only its own loopback.
	targetScript = `while true; do echo hello-from-target | nc -l -s 127.0.0.1 -p 9000; done`
)

func dockerTest(t *testing.T) {
	t.Helper()
	if os.Getenv("ABX_DOCKER_TEST") != "1" {
		t.Skip("set ABX_DOCKER_TEST=1 to run Docker integration tests")
	}
}

func runDocker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command(DockerBin, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func randName(prefix string) string {
	b := make([]byte, 4)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// target starts a container serving 127.0.0.1:9000 and removes it after
// the test.
func target(t *testing.T, extra ...string) string {
	t.Helper()
	name := randName("abx-test-target-")
	args := append([]string{"run", "-d", "--name", name, "--label", testLabel}, extra...)
	args = append(args, targetImage, "sh", "-c", targetScript)
	runDocker(t, args...)
	t.Cleanup(func() { exec.Command(DockerBin, "rm", "-f", name).Run() })
	waitTarget(t, name)
	return name
}

func waitTarget(t *testing.T, name string) {
	t.Helper()
	for i := 0; i < 100; i++ {
		out, _ := exec.Command(DockerBin, "exec", name, "netstat", "-ltn").CombinedOutput()
		if strings.Contains(string(out), "127.0.0.1:9000") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s does not listen on 127.0.0.1:9000", name)
}

var relayBin struct {
	once sync.Once
	path string
	err  error
}

// relayBinary returns a linux agentbox-exec built from this checkout.
func relayBinary(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("ABX_RELAY_BIN"); p != "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			t.Fatal(err)
		}
		return abs
	}
	relayBin.once.Do(func() {
		arch := map[string]string{"aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64", "amd64": "amd64"}
		out, err := exec.Command(DockerBin, "info", "--format", "{{.Architecture}}").Output()
		goarch := arch[strings.TrimSpace(string(out))]
		if err != nil || goarch == "" {
			relayBin.err = fmt.Errorf("docker architecture %q: %v", out, err)
			return
		}
		dir, err := os.MkdirTemp("", "abx-test-relay-")
		if err != nil {
			relayBin.err = err
			return
		}
		relayBin.path = filepath.Join(dir, "agentbox-exec")
		cmd := exec.Command("go", "build", "-o", relayBin.path, "../../cmd/agentbox-exec")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+goarch)
		if out, err := cmd.CombinedOutput(); err != nil {
			relayBin.err = fmt.Errorf("build relay: %v: %s", err, out)
		}
	})
	if relayBin.err != nil {
		t.Fatal(relayBin.err)
	}
	return relayBin.path
}

func helperImage() string {
	if v := os.Getenv("ABX_RELAY_IMAGE"); v != "" {
		return v
	}
	return defaultImage
}

func helperLauncher(t *testing.T, container, owner string) *Launcher {
	return &Launcher{
		Container:        container,
		Method:           MethodHelper,
		HelperImage:      helperImage(),
		HelperEntrypoint: "/relay",
		HelperArgs:       []string{"-v", relayBinary(t) + ":/relay:ro", "--label", testLabel},
		Owner:            owner,
	}
}

func helpersOf(t *testing.T, owner string) []Helper {
	t.Helper()
	hs, err := ListHelpers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var mine []Helper
	for _, h := range hs {
		if h.Owner == owner {
			mine = append(mine, h)
		}
	}
	return mine
}

// cleanupHelpers removes helpers left by a failed test.
func cleanupHelpers(t *testing.T, owner string) {
	t.Cleanup(func() {
		var ids []string
		for _, h := range helpersOf(t, owner) {
			ids = append(ids, h.ID)
		}
		RemoveHelpers(context.Background(), ids...)
	})
}

func waitHelpers(t *testing.T, owner string, n int, d time.Duration) (time.Duration, []Helper) {
	t.Helper()
	start := time.Now()
	for {
		hs := helpersOf(t, owner)
		if len(hs) == n {
			return time.Since(start), hs
		}
		if time.Since(start) > d {
			t.Fatalf("owner %s has %d helpers after %v, want %d", owner, len(hs), d, n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func readHello(t *testing.T, f Forwarder) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The target's nc restarts between connections; retry a refusal.
	var c net.Conn
	var err error
	for i := 0; i < 50; i++ {
		if c, err = f.Dial(ctx, "127.0.0.1", 9000); err == nil || !strings.Contains(err.Error(), "refused") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	b, err := io.ReadAll(c)
	if err != nil || strings.TrimSpace(string(b)) != "hello-from-target" {
		t.Fatalf("dial read %q, %v", b, err)
	}
}

// Forwarder is the interface the SSH server consumes.
type Forwarder interface {
	Dial(ctx context.Context, host string, port uint32) (net.Conn, error)
	Listen(ctx context.Context, host string, port uint32) (net.Listener, error)
}

var _ Forwarder = (*Client)(nil)

// checkListen listens in the target and connects from inside it.
func checkListen(t *testing.T, f Forwarder, container string) net.Listener {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ln, err := f.Listen(ctx, "127.0.0.1", 0)
	if err != nil {
		t.Fatal(err)
	}
	p := port(ln.Addr())
	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- err.Error()
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(10 * time.Second))
		line, _ := bufio.NewReader(c).ReadString('\n')
		c.Write([]byte("pong\n"))
		got <- line
	}()
	out := runDocker(t, "exec", container, "sh", "-c", fmt.Sprintf("{ echo ping; sleep 2; } | nc 127.0.0.1 %d", p))
	if line := <-got; line != "ping\n" || out != "pong" {
		t.Fatalf("listen: relay read %q, target read %q", line, out)
	}
	return ln
}

func TestDockerHelper(t *testing.T) {
	dockerTest(t)
	tg := target(t)
	owner := randName("abx-test-owner-")
	cleanupHelpers(t, owner)
	c := NewClient(helperLauncher(t, tg, owner))
	start := time.Now()
	readHello(t, c)
	t.Logf("first dial (helper start) %v", time.Since(start))
	start = time.Now()
	readHello(t, c)
	t.Logf("second dial %v", time.Since(start))
	ln := checkListen(t, c, tg)
	ln.Close()
	hs := helpersOf(t, owner)
	if len(hs) != 1 || !hs[0].Running || len(hs[0].Target) != 64 {
		t.Fatalf("helpers %+v", hs)
	}
	c.Close()
	d, _ := waitHelpers(t, owner, 0, 15*time.Second)
	t.Logf("helper removed %v after Client.Close", d)
	if _, err := c.Dial(context.Background(), "127.0.0.1", 9000); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Dial after Close: %v", err)
	}
}

func TestDockerHelperIdle(t *testing.T) {
	dockerTest(t)
	tg := target(t)
	owner := randName("abx-test-owner-")
	cleanupHelpers(t, owner)
	c := NewClient(helperLauncher(t, tg, owner))
	c.IdleTimeout = 500 * time.Millisecond
	defer c.Close()
	readHello(t, c)
	d, _ := waitHelpers(t, owner, 0, 15*time.Second)
	t.Logf("idle helper removed after %v", d)
	readHello(t, c) // lazily restarted
}

func TestDockerNotRunning(t *testing.T) {
	dockerTest(t)
	tg := target(t)
	id := runDocker(t, "inspect", "-f", "{{.Id}}", tg)
	runDocker(t, "stop", "-t", "0", tg)
	l := helperLauncher(t, tg, randName("abx-test-owner-"))
	if _, _, err := l.Start(context.Background(), 0); !errors.Is(err, ErrNotRunning) {
		t.Errorf("Start on stopped target: %v", err)
	}
	// The daemon refuses the helper itself with exit 125.
	_, err := l.startHelper(context.Background(), State{ID: id}, 0)
	if !errors.Is(err, ErrNotRunning) {
		t.Errorf("helper on stopped target: %v", err)
	}
	t.Logf("helper error: %v", err)
}

// TestDockerKilledClient SIGKILLs a client process and its docker CLI; the
// daemon closes the helper's stdin, the relay exits and --rm removes it.
func TestDockerKilledClient(t *testing.T) {
	dockerTest(t)
	tg := target(t)
	owner := randName("abx-test-owner-")
	cleanupHelpers(t, owner)
	child := startChild(t, tg, "helper", owner)
	if hs := helpersOf(t, owner); len(hs) != 1 {
		t.Fatalf("helpers %+v", hs)
	}
	syscall.Kill(-child.Process.Pid, syscall.SIGKILL)
	child.Wait()
	d, _ := waitHelpers(t, owner, 0, 20*time.Second)
	t.Logf("helper removed %v after SIGKILL", d)
}

// startChild runs TestDockerChild in its own process group; it returns
// once the child has a relay with an open stream and listener.
func startChild(t *testing.T, container, method, owner string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDockerChild$", "-test.v")
	cmd.Env = append(os.Environ(), "ABX_NETRELAY_CHILD="+container, "ABX_NETRELAY_METHOD="+method,
		"ABX_NETRELAY_OWNER="+owner, "ABX_RELAY_BIN="+relayBinary(t))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() })
	ready := make(chan bool, 1)
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if sc.Text() == "child-ready" {
				ready <- true
				io.Copy(io.Discard, out)
				return
			}
		}
		ready <- false
	}()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("child exited before ready")
		}
	case <-time.After(60 * time.Second):
		t.Fatal("child not ready")
	}
	return cmd
}

func TestDockerChild(t *testing.T) {
	tg := os.Getenv("ABX_NETRELAY_CHILD")
	if tg == "" {
		t.Skip("child process only")
	}
	var l *Launcher
	switch os.Getenv("ABX_NETRELAY_METHOD") {
	case "helper":
		l = helperLauncher(t, tg, os.Getenv("ABX_NETRELAY_OWNER"))
	case "exec":
		l = &Launcher{Container: tg, Method: MethodExec}
	}
	c := NewClient(l)
	c.IdleTimeout = -1
	ctx := context.Background()
	conn, err := c.Dial(ctx, "127.0.0.1", 9000)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := c.Listen(ctx, "127.0.0.1", 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("child-ready")
	time.Sleep(10 * time.Minute)
	conn.Close()
	ln.Close()
}

// TestDockerTargetRestart: a restart moves the target to a new netns; the
// watch closes the old relay and the next call starts a new one.
func TestDockerTargetRestart(t *testing.T) {
	dockerTest(t)
	tg := target(t)
	owner := randName("abx-test-owner-")
	cleanupHelpers(t, owner)
	c := NewClient(helperLauncher(t, tg, owner))
	defer c.Close()
	readHello(t, c)
	ln := checkListen(t, c, tg)
	_, before := waitHelpers(t, owner, 1, 5*time.Second)
	accept := make(chan error, 1)
	go func() {
		_, err := ln.Accept()
		accept <- err
	}()
	start := time.Now()
	runDocker(t, "restart", "-t", "0", tg)
	select {
	case err := <-accept:
		if !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("Accept after restart: %v", err)
		}
		t.Logf("old relay closed %v after restart began", time.Since(start))
	case <-time.After(30 * time.Second):
		t.Fatal("relay not closed after target restart")
	}
	waitTarget(t, tg)
	readHello(t, c)
	checkListen(t, c, tg).Close()
	_, after := waitHelpers(t, owner, 1, 15*time.Second)
	if after[0].ID == before[0].ID {
		t.Fatal("helper was not replaced")
	}
}

// TestDockerExec covers the workspace path: docker exec of the container's
// own agentbox-exec, here a test relay mounted over the image path.
func TestDockerExec(t *testing.T) {
	dockerTest(t)
	tg := target(t, "-v", relayBinary(t)+":"+GuestExecBin+":ro")
	l, err := Select(context.Background(), tg, true, "")
	if err != nil || l.Method != MethodExec {
		t.Fatalf("Select: %+v %v", l, err)
	}
	c := NewClient(l)
	defer c.Close()
	readHello(t, c)
	checkListen(t, c, tg).Close()

	// A killed client: docker exec gives no StdinOnce, so report how the
	// relay ends.
	child := startChild(t, tg, "exec", "")
	relays := func() int {
		out := runDocker(t, "exec", tg, "ps", "-o", "args")
		return strings.Count(out, GuestFlag)
	}
	n := relays()
	syscall.Kill(-child.Process.Pid, syscall.SIGKILL)
	child.Wait()
	start := time.Now()
	for relays() >= n {
		if time.Since(start) > 45*time.Second {
			t.Fatal("exec relay survived its killed client")
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("exec relay ended %v after SIGKILL of its client", time.Since(start))
}

func TestDockerSelectHelper(t *testing.T) {
	dockerTest(t)
	tg := target(t)
	l, err := Select(context.Background(), tg, false, helperImage())
	if err != nil {
		t.Fatal(err)
	}
	want := MethodHelper
	if runtime.GOOS == "linux" && nsenterUsable() {
		if out, _ := exec.Command(DockerBin, "info", "--format", "{{json .SecurityOptions}}").Output(); strings.Contains(string(out), "rootless") {
			want = MethodNsenter
		}
	}
	if l.Method != want {
		t.Errorf("method %v, want %v", l.Method, want)
	}
}

func TestDockerRemoveHelpers(t *testing.T) {
	dockerTest(t)
	tg := target(t)
	owner := randName("abx-test-owner-")
	cleanupHelpers(t, owner)
	l := helperLauncher(t, tg, owner)
	s, _, err := l.Start(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	_, hs := waitHelpers(t, owner, 1, 5*time.Second)
	if err := RemoveHelpers(context.Background(), hs[0].ID, "abx-test-no-such-container"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("session survived helper removal")
	}
	waitHelpers(t, owner, 0, 5*time.Second)
}

func TestDockerPublished(t *testing.T) {
	dockerTest(t)
	name := randName("abx-test-pub-")
	runDocker(t, "run", "-d", "--name", name, "--label", testLabel, "-p", "127.0.0.1:0:80", targetImage,
		"sh", "-c", "while true; do echo hello-published | nc -l -p 80; done")
	t.Cleanup(func() { exec.Command(DockerBin, "rm", "-f", name).Run() })
	addr, ok, err := PublishedAddr(context.Background(), name, 80)
	if err != nil || !ok || !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("PublishedAddr: %q %v %v", addr, ok, err)
	}
	var b []byte
	for i := 0; i < 50; i++ {
		if c, err := net.Dial("tcp", addr); err == nil {
			c.SetReadDeadline(time.Now().Add(5 * time.Second))
			b, _ = io.ReadAll(c)
			c.Close()
			if len(b) > 0 {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if strings.TrimSpace(string(b)) != "hello-published" {
		t.Fatalf("published read %q", b)
	}
	if _, ok, err := PublishedAddr(context.Background(), name, 81); ok || err != nil {
		t.Errorf("unpublished port: %v %v", ok, err)
	}
}

// TestDockerNsenter needs rootless Docker on Linux: ABX_NSENTER_TEST=1.
func TestDockerNsenter(t *testing.T) {
	dockerTest(t)
	if runtime.GOOS != "linux" || os.Getenv("ABX_NSENTER_TEST") != "1" {
		t.Skip("set ABX_NSENTER_TEST=1 on Linux with rootless Docker")
	}
	dir := t.TempDir()
	self := filepath.Join(dir, "agentbox")
	if out, err := exec.Command("go", "build", "-o", self, "../../cmd/agentbox").CombinedOutput(); err != nil {
		t.Fatalf("build agentbox: %v: %s", err, out)
	}
	tg := target(t)
	l := &Launcher{Container: tg, Method: MethodNsenter, Self: self}
	c := NewClient(l)
	defer c.Close()
	start := time.Now()
	readHello(t, c)
	t.Logf("first dial (nsenter start) %v", time.Since(start))
	ln := checkListen(t, c, tg)
	accept := make(chan error, 1)
	go func() { _, err := ln.Accept(); accept <- err }()
	runDocker(t, "restart", "-t", "0", tg)
	select {
	case err := <-accept:
		if !errors.Is(err, ErrSessionClosed) {
			t.Fatalf("Accept after restart: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("relay not closed after target restart")
	}
	waitTarget(t, tg)
	readHello(t, c)
	checkListen(t, c, tg).Close()
}
