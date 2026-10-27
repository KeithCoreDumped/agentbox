//go:build linux

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/KeithCoreDumped/agentbox/internal/linkagent"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
	"golang.org/x/sys/unix"
)

func init() {
	uvTestHelper = func() {
		if len(os.Args) > 1 {
			a := os.Args[1:]
			switch a[0] {
			case "--uv-test-capability":
				runtime.LockOSThread()
				fd, e := installListener()
				if e != nil {
					fmt.Fprintf(os.Stderr, "errno=%d: %v\n", linkErrno(e), e)
					os.Exit(77)
				}
				unix.Close(fd)
				os.Exit(0)
			case "--uv-stage":
				if os.Getenv("AGENTBOX_TEST_UV_STAGE_HANG") == "1" {
					time.Sleep(10 * time.Second)
				}
				os.Exit(uvStage(a[1:]))
			case "--uv-test-external":
				os.Exit(superviseUV(a[2], a[3:], a[1], time.Second))
			case "--uv-test-signals":
				ch := make(chan os.Signal, 8)
				signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
				os.WriteFile(a[1], []byte("ready"), 0600)
				<-ch
				count := 1
				timer := time.NewTimer(150 * time.Millisecond)
				for {
					select {
					case <-ch:
						count++
					case <-timer.C:
						os.WriteFile(a[1], []byte(fmt.Sprint(count)), 0600)
						os.Exit(42)
					}
				}
			case "--uv-test-stop":
				os.WriteFile(a[1], []byte(fmt.Sprint(os.Getpid())), 0600)
				for {
					if _, e := os.Stat(a[1] + ".go"); e == nil {
						os.Exit(42)
					}
					time.Sleep(10 * time.Millisecond)
				}
			case "--uv-test-fallback":
				if e := unix.Linkat(unix.AT_FDCWD, a[1], unix.AT_FDCWD, a[2], 0); e != nil {
					os.WriteFile(a[2], []byte("copied"), 0600)
				}
				os.Exit(0)
			case "--uv-test-link":
				if e := unix.Linkat(unix.AT_FDCWD, a[1], unix.AT_FDCWD, a[2], 0); e != nil {
					fmt.Fprintln(os.Stderr, e)
					os.Exit(23)
				}
				os.Exit(17)
			case "--uv-test-supervise":
				self, _ := os.Executable()
				os.Exit(superviseUV(self, append([]string{"test-uv"}, a[2:]...), a[1], 200*time.Millisecond))
			case "--uv-test-nest":
				self, _ := os.Executable()
				os.Exit(superviseUV(self, []string{"test-uv", "--uv-test-link", a[2], a[3]}, a[1], time.Second))
			case "--uv-test-foreign":
				os.Exit(foreignListener(a[1:]))
			}
		}
	}
}
func foreignListener(a []string) int {
	runtime.LockOSThread()
	fd, e := installListener()
	if e != nil {
		return uvError(e)
	}
	defer unix.Close(fd)
	// This listener deliberately runs in the same executable as the supervisor.
	// It proves that an executable/ancestor identity check would be insufficient.
	if a[0] != "silent" {
		go func() {
			for {
				var n notification
				if ioctl(fd, unix.SECCOMP_IOCTL_NOTIF_RECV, unsafe.Pointer(&n)) != nil {
					return
				}
				r := notificationResponse{ID: n.ID, Error: -int32(unix.EPERM)}
				if a[0] == "continue" {
					r.Error = 0
					r.Flags = unix.SECCOMP_USER_NOTIF_FLAG_CONTINUE
				}
				if a[0] == "close" {
					unix.Close(fd)
					return
				}
				ioctl(fd, unix.SECCOMP_IOCTL_NOTIF_SEND, unsafe.Pointer(&r))
			}
		}()
	}
	self, _ := os.Executable()
	cmd := exec.Command(self, append([]string{"--uv-test-supervise"}, a[1:]...)...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if e = cmd.Run(); e != nil {
		if x, ok := e.(*exec.ExitError); ok {
			return x.ExitCode()
		}
		return 99
	}
	return 0
}
func testAgent(t *testing.T, handler func(linkagent.Request) linkagent.Response) string {
	return testAgentProtocol(t, linkagent.Protocol, handler)
}
func testAgentProtocol(t *testing.T, version int, handler func(linkagent.Request) linkagent.Response) string {
	t.Helper()
	root, e := os.MkdirTemp("", "abx-listener-")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	p := root + "/s"
	l, e := net.Listen("unix", p)
	if e != nil {
		t.Fatal(e)
	}
	var mu sync.Mutex
	cs := []net.Conn{}
	t.Cleanup(func() {
		l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range cs {
			c.Close()
		}
	})
	go func() {
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			mu.Lock()
			cs = append(cs, c)
			mu.Unlock()
			go func() {
				defer c.Close()
				dec := json.NewDecoder(c)
				enc := json.NewEncoder(c)
				var h struct{ Version int }
				if dec.Decode(&h) != nil {
					return
				}
				enc.Encode(struct{ Version int }{version})
				for {
					var q linkagent.Request
					if dec.Decode(&q) != nil {
						return
					}
					var a linkagent.Response
					if !q.Ping {
						a = handler(q)
					}
					if a.Errno == -1 {
						return
					}
					if enc.Encode(a) != nil {
						return
					}
				}
			}()
		}
	}()
	return p
}
func runSupervisor(t *testing.T, socket string, args ...string) (int, string) {
	t.Helper()
	self, _ := os.Executable()
	cmd := exec.Command(self, append([]string{"--uv-test-supervise", socket}, args...)...)
	b, e := cmd.CombinedOutput()
	if e == nil {
		return 0, string(b)
	}
	if x, ok := e.(*exec.ExitError); ok {
		return x.ExitCode(), string(b)
	}
	t.Fatal(e)
	return -1, string(b)
}
func TestUVRoleAndExactProbe(t *testing.T) {
	if !uvRole("/run/agentbox/tools/bin/uv") || !uvRole("uvx") || uvRole("uv-other") {
		t.Fatal("role detection")
	}
	nr := int32(265)
	if runtime.GOARCH == "arm64" {
		nr = 37
	}
	n := notification{Data: seccompData{Nr: nr}}
	if !isProbe(n, "", probeTarget, unix.AT_FDCWD, unix.AT_FDCWD, 0) {
		t.Fatal("probe not recognized")
	}
	for _, src := range []string{"x", "/missing"} {
		if isProbe(n, src, probeTarget, unix.AT_FDCWD, unix.AT_FDCWD, 0) {
			t.Fatal("nonempty source accepted")
		}
	}
	if isProbe(n, "", probeTarget, 0, unix.AT_FDCWD, 0) || isProbe(n, "", probeTarget, unix.AT_FDCWD, unix.AT_FDCWD, unix.AT_EMPTY_PATH) {
		t.Fatal("imprecise probe")
	}
	// With no listener the empty source must fail, even if the target exists.
	if e := unix.Linkat(unix.AT_FDCWD, "", unix.AT_FDCWD, probeTarget, 0); e != unix.ENOENT {
		t.Fatal(e)
	}
}
func requireNewListener(t *testing.T) {
	t.Helper()
	self, _ := os.Executable()
	b, e := exec.Command(self, "--uv-test-capability").CombinedOutput()
	if e != nil {
		var exit *exec.ExitError
		if errors.As(e, &exit) && exit.ExitCode() == 77 {
			for _, n := range []int{int(unix.EBUSY), int(unix.EPERM), int(unix.EACCES), int(unix.ENOSYS)} {
				if strings.Contains(string(b), fmt.Sprintf("errno=%d:", n)) {
					t.Skipf("environment cannot install a new seccomp listener: %s", b)
				}
			}
		}
		t.Fatalf("listener installation failed: %s (%v)", b, e)
	}
}
func TestUVRealSeccompAndNested(t *testing.T) {
	requireNewListener(t)
	for _, nested := range []bool{false, true} {
		t.Run(fmt.Sprint(nested), func(t *testing.T) {
			root := t.TempDir()
			source := root + "/source"
			dest := root + "/dest"
			os.WriteFile(source, []byte("data"), 0644)
			socket := testAgent(t, func(q linkagent.Request) linkagent.Response {
				if q.Source != "archive-v0/a/file" || q.Target != dest || q.Flags != 0 {
					return linkagent.Response{Errno: int(unix.EINVAL)}
				}
				if e := os.Link(source, dest); e != nil {
					return linkagent.Response{Errno: linkErrno(e)}
				}
				return linkagent.Response{}
			})
			args := []string{"--uv-test-link", uvcache.GuestMerged + "/archive-v0/a/file", dest}
			if nested {
				args = append([]string{"--uv-test-nest", socket}, args[1:]...)
			}
			code, b := runSupervisor(t, socket, args...)
			if code != 17 {
				t.Fatalf("code %d: %s", code, b)
			}
			a, _ := os.Stat(source)
			d, e := os.Stat(dest)
			if e != nil || !os.SameFile(a, d) {
				t.Fatalf("not a hardlink: %v", e)
			}
		})
	}
}
func TestUVNonCacheLinksContinue(t *testing.T) {
	requireNewListener(t)
	root := t.TempDir()
	os.WriteFile(root+"/src", []byte("data"), 0644)
	socket := testAgent(t, func(linkagent.Request) linkagent.Response {
		t.Error("non-cache request brokered")
		return linkagent.Response{}
	})
	code, b := runSupervisor(t, socket, "--uv-test-link", root+"/src", root+"/dst")
	if code != 17 {
		t.Fatalf("%d %s", code, b)
	}
	a, _ := os.Stat(root + "/src")
	d, _ := os.Stat(root + "/dst")
	if d == nil || !os.SameFile(a, d) {
		t.Fatal("kernel link failed")
	}
}
func TestUVForeignListenerProbe(t *testing.T) {
	requireNewListener(t)
	socket := testAgent(t, func(linkagent.Request) linkagent.Response { return linkagent.Response{} })
	self, _ := os.Executable()
	for _, mode := range []string{"continue", "error", "silent", "close"} {
		t.Run(mode, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "executed")
			cmd := exec.Command(self, "--uv-test-foreign", mode, socket, "--uv-test-link", uvcache.GuestMerged+"/archive-v0/a/file", marker)
			start := time.Now()
			b, e := cmd.CombinedOutput()
			if e == nil {
				t.Fatalf("foreign listener accepted: %s", b)
			}
			if time.Since(start) > 5*time.Second {
				t.Fatal("unbounded listener probe")
			}
			if !strings.Contains(string(b), "listener") {
				t.Fatalf("missing diagnostic: %s", b)
			}
			if _, e := os.Stat(marker); !os.IsNotExist(e) {
				t.Fatal("uv executed")
			}
		})
	}
}
func TestUVMissingSocketDoesNotExecute(t *testing.T) {
	code, b := runSupervisor(t, "/nonexistent/agentbox-socket", "--uv-test-link", "missing", "missing")
	if code != uvFailure || !strings.Contains(b, linkagent.WarningPrefix) {
		t.Fatalf("%d %s", code, b)
	}
}

func TestListenerTransferAndUnresponsivePeerTimeout(t *testing.T) {
	pair, e := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if e != nil {
		t.Fatal(e)
	}
	defer unix.Close(pair[0])
	defer unix.Close(pair[1])
	start := time.Now()
	if fd, e := receiveListener(pair[0], 30*time.Millisecond); e == nil || fd != -1 {
		t.Fatal(fd, e)
	}
	if d := time.Since(start); d < 20*time.Millisecond || d > time.Second {
		t.Fatal("unbounded handshake", d)
	}
	file, e := os.Open("/dev/null")
	if e != nil {
		t.Fatal(e)
	}
	defer file.Close()
	if e = unix.Sendmsg(pair[1], []byte{'L'}, unix.UnixRights(int(file.Fd())), nil, 0); e != nil {
		t.Fatal(e)
	}
	fd, e := receiveListener(pair[0], time.Second)
	if e != nil || fd < 0 {
		t.Fatal(fd, e)
	}
	unix.Close(fd)
}
func TestSeccompFilterDecisions(t *testing.T) {
	p, e := filterProgram()
	if e != nil {
		t.Fatal(e)
	}
	eval := func(arch, nr uint32) uint32 {
		var a uint32
		for pc := 0; pc < len(p); pc++ {
			f := p[pc]
			switch f.Code {
			case unix.BPF_LD | unix.BPF_W | unix.BPF_ABS:
				if f.K == 4 {
					a = arch
				} else {
					a = nr
				}
			case unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K:
				if a == f.K {
					pc += int(f.Jt)
				} else {
					pc += int(f.Jf)
				}
			case unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K:
				if a&f.K != 0 {
					pc += int(f.Jt)
				} else {
					pc += int(f.Jf)
				}
			case unix.BPF_RET | unix.BPF_K:
				return f.K
			default:
				t.Fatalf("unknown BPF instruction %x", f.Code)
			}
		}
		t.Fatal("filter fell through")
		return 0
	}
	arch := uint32(unix.AUDIT_ARCH_X86_64)
	linkat := uint32(265)
	if runtime.GOARCH == "arm64" {
		arch = unix.AUDIT_ARCH_AARCH64
		linkat = 37
	}
	if eval(arch, linkat) != unix.SECCOMP_RET_USER_NOTIF || eval(arch, 0) != unix.SECCOMP_RET_ALLOW || eval(unix.AUDIT_ARCH_I386, 9) != unix.SECCOMP_RET_ALLOW || eval(0, linkat) != unix.SECCOMP_RET_ALLOW {
		t.Fatal("incorrect filter decisions")
	}
	if runtime.GOARCH == "amd64" && (eval(arch, 86) != unix.SECCOMP_RET_USER_NOTIF || eval(arch, 0x40000000|265) != unix.SECCOMP_RET_ALLOW || eval(arch, 0x40000000|86) != unix.SECCOMP_RET_ALLOW) {
		t.Fatal("incorrect amd64 ABI handling")
	}
	if runtime.GOARCH == "arm64" && eval(arch, 0xffffffff) != unix.SECCOMP_RET_ALLOW {
		t.Fatal("arm64 intercepts nonexistent link syscall")
	}
}

func TestUVHandshakeMismatchDoesNotExecute(t *testing.T) {
	socket := testAgentProtocol(t, linkagent.Protocol-1, func(linkagent.Request) linkagent.Response {
		t.Error("request after failed handshake")
		return linkagent.Response{}
	})
	code, b := runSupervisor(t, socket, "--uv-test-link", "missing", "missing")
	if code != uvFailure || !strings.Contains(b, "upgrade") {
		t.Fatalf("%d %s", code, b)
	}
}
func TestUVInfrastructureLossVersusNaturalFailure(t *testing.T) {
	requireNewListener(t)
	for _, infra := range []bool{true, false} {
		t.Run(fmt.Sprint(infra), func(t *testing.T) {
			socket := testAgent(t, func(linkagent.Request) linkagent.Response {
				if infra {
					return linkagent.Response{Errno: -1}
				}
				return linkagent.Response{Errno: int(unix.EXDEV), Category: "target"}
			})
			marker := filepath.Join(t.TempDir(), "fallback")
			code, b := runSupervisor(t, socket, "--uv-test-fallback", uvcache.GuestMerged+"/archive-v0/a/file", marker)
			_, e := os.Stat(marker)
			if infra {
				if code != uvFailure || !os.IsNotExist(e) {
					t.Fatalf("infrastructure loss allowed fallback: %d %s %v", code, b, e)
				}
			} else if code != 0 || e != nil {
				t.Fatalf("natural failure prevented fallback: %d %s %v", code, b, e)
			}
		})
	}
}
func TestUVArgumentsEnvironmentCwdAndExitCode(t *testing.T) {
	requireNewListener(t)
	socket := testAgent(t, func(linkagent.Request) linkagent.Response { return linkagent.Response{} })
	self, _ := os.Executable()
	root := t.TempDir()
	cmd := exec.Command(self, "--uv-test-external", socket, "/bin/sh", "original-argv0", "-c", `printf '%s|%s|%s' "$0" "$1" "$UV_TEST_ENV"; test "$PWD" = "$UV_TEST_CWD" || exit 99; exit 37`, "name", "a b")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "UV_TEST_ENV=env value", "UV_TEST_CWD="+root)
	b, e := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(e, &exit) || exit.ExitCode() != 37 || string(b) != "name|a b|env value" {
		t.Fatalf("%s %v", b, e)
	}
}
func TestUVSignalsDeliveredOnce(t *testing.T) {
	requireNewListener(t)
	socket := testAgent(t, func(linkagent.Request) linkagent.Response { return linkagent.Response{} })
	self, _ := os.Executable()
	for _, terminal := range []bool{false, true} {
		t.Run(fmt.Sprint(terminal), func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "signals")
			cmd := exec.Command(self, "--uv-test-supervise", socket, "--uv-test-signals", marker)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if e := cmd.Start(); e != nil {
				t.Fatal(e)
			}
			defer unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
			deadline := time.Now().Add(5 * time.Second)
			for {
				b, _ := os.ReadFile(marker)
				if string(b) == "ready" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("child did not become ready")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if terminal {
				unix.Kill(-cmd.Process.Pid, unix.SIGINT)
			} else {
				cmd.Process.Signal(syscall.SIGTERM)
			}
			e := cmd.Wait()
			b, _ := os.ReadFile(marker)
			var exit *exec.ExitError
			if !errors.As(e, &exit) || exit.ExitCode() != 42 || string(b) != "1" {
				t.Fatalf("signals duplicated or lost: %s %v", b, e)
			}
		})
	}
}
func procState(pid int) byte {
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	i := strings.LastIndexByte(string(b), ')')
	if i < 0 || i+2 >= len(b) {
		return 0
	}
	return b[i+2]
}
func TestUVStopAndContinueWithChild(t *testing.T) {
	requireNewListener(t)
	socket := testAgent(t, func(linkagent.Request) linkagent.Response { return linkagent.Response{} })
	self, _ := os.Executable()
	marker := filepath.Join(t.TempDir(), "pid")
	cmd := exec.Command(self, "--uv-test-supervise", socket, "--uv-test-stop", marker)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if e := cmd.Start(); e != nil {
		t.Fatal(e)
	}
	defer unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
	wait := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
		}
	}
	child := 0
	wait("child did not become ready", func() bool {
		b, _ := os.ReadFile(marker)
		fmt.Sscan(string(b), &child)
		return child > 0
	})
	unix.Kill(-cmd.Process.Pid, unix.SIGTSTP)
	wait("launcher and child did not both stop", func() bool {
		return procState(cmd.Process.Pid) == 'T' && procState(child) == 'T'
	})
	unix.Kill(-cmd.Process.Pid, unix.SIGCONT)
	wait("launcher and child did not both resume", func() bool {
		return procState(cmd.Process.Pid) != 'T' && procState(child) != 'T'
	})
	os.WriteFile(marker+".go", nil, 0600)
	e := cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(e, &exit) || exit.ExitCode() != 42 {
		t.Fatalf("unexpected exit after SIGCONT: %v", e)
	}
}

func TestTargetCanonicalizationPreservesSymlinkDotDotOrder(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(root+"/real/child", 0700)
	if e := os.Symlink(root+"/real/child", root+"/alias"); e != nil {
		t.Fatal(e)
	}
	raw, e := absoluteTracePath(uint32(os.Getpid()), unix.AT_FDCWD, root+"/alias/../file")
	if e != nil {
		t.Fatal(e)
	}
	p, e := canonicalTarget(raw)
	if e != nil || p != root+"/real/file" {
		t.Fatal(p, e)
	}
	for _, p := range []string{root + "/alias/", root + "/.", root + "/.."} {
		if _, e := canonicalTarget(p); e == nil {
			t.Fatal("accepted invalid final component", p)
		}
	}
}

func TestUVHandshakeTimeoutTerminatesStage(t *testing.T) {
	t.Setenv("AGENTBOX_TEST_UV_STAGE_HANG", "1")
	socket := testAgent(t, func(linkagent.Request) linkagent.Response {
		t.Error("uv ran during handshake")
		return linkagent.Response{}
	})
	start := time.Now()
	code, b := runSupervisor(t, socket, "--uv-test-link", "missing", "missing")
	if code != uvFailure || !strings.Contains(b, "timeout") || time.Since(start) > 2*time.Second {
		t.Fatalf("%d %s", code, b)
	}
}
func TestUVAmbientForeignListenerFailsClosed(t *testing.T) {
	self, _ := os.Executable()
	b, e := exec.Command(self, "--uv-test-capability").CombinedOutput()
	if e == nil || !strings.Contains(string(b), fmt.Sprintf("errno=%d:", unix.EBUSY)) {
		t.Skip("no ambient listener; explicit foreign-listener tests cover this environment")
	}
	socket := testAgent(t, func(linkagent.Request) linkagent.Response {
		t.Error("uv ran through foreign listener")
		return linkagent.Response{}
	})
	marker := filepath.Join(t.TempDir(), "copied")
	code, b2 := runSupervisor(t, socket, "--uv-test-fallback", uvcache.GuestMerged+"/archive-v0/a/file", marker)
	if code != uvFailure || !strings.Contains(b2, "probe") {
		t.Fatalf("%d %s", code, b2)
	}
	if _, e := os.Stat(marker); !os.IsNotExist(e) {
		t.Fatal("uv ran without a confirmed listener")
	}
}
