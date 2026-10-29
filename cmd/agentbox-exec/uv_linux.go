//go:build linux

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/KeithCoreDumped/agentbox/internal/linkagent"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/tools"
	"github.com/KeithCoreDumped/agentbox/internal/uvcache"
	"golang.org/x/sys/unix"
)

const probeTarget = "/__agentbox_uv_listener_probe_v1__"
const uvFailure = 91

type seccompData struct {
	Nr   int32
	Arch uint32
	IP   uint64
	Args [6]uint64
}
type notification struct {
	ID    uint64
	PID   uint32
	Flags uint32
	Data  seccompData
}
type notificationResponse struct {
	ID    uint64
	Value int64
	Error int32
	Flags uint32
}

func ioctl(fd int, op uint, p unsafe.Pointer) error {
	_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(op), uintptr(p))
	if e != 0 {
		return e
	}
	return nil
}
func uvError(e error) int {
	fmt.Fprintf(os.Stderr, "%s%v; run agentbox doctor (or agentbox upgrade for a protocol mismatch)\n", linkagent.WarningPrefix, e)
	return uvFailure
}
func uvRole(argv0 string) bool { n := filepath.Base(argv0); return n == "uv" || n == "uvx" }
func uvExecutable(role string) (string, error) {
	f, e := os.Open(filepath.Join(paths.GuestRunDir, "tools.json"))
	if e != nil {
		return "", e
	}
	defer f.Close()
	var entries map[string]tools.Entry
	if e = json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&entries); e != nil {
		return "", e
	}
	entry, ok := entries["uv"]
	if !ok || entry.Directory == "" || entry.Reason != "" || entry.Name != "uv" {
		return "", errors.New("host uv is unavailable")
	}
	if _, ok = entry.Executables[role]; !ok {
		return "", fmt.Errorf("host %s is unavailable", role)
	}
	p := entry.Guest(role)
	if filepath.Clean(entry.Directory) != entry.Directory || strings.Contains(entry.Directory, "/") || entry.Directory == "." || entry.Directory == ".." {
		return "", errors.New("invalid uv tool metadata")
	}
	return p, nil
}
func filterProgram() ([]unix.SockFilter, error) {
	var arch uint32
	var link, linkat uint32
	switch runtime.GOARCH {
	case "amd64":
		arch = unix.AUDIT_ARCH_X86_64
		link = 86
		linkat = 265
	case "arm64":
		arch = unix.AUDIT_ARCH_AARCH64
		link = 0xffffffff
		linkat = 37
	default:
		return nil, errors.New("unsupported seccomp architecture")
	}
	// Foreign ABI calls (i386, x32) pass through: their links run in the kernel
	// and fail or copy naturally; the host link agent is the security boundary.
	p := []unix.SockFilter{
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 4},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 1, K: arch},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
	}
	if runtime.GOARCH == "amd64" {
		p = append(p, unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K, Jf: 1, K: 0x40000000}, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW})
		p = append(p, unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 2, K: link})
	}
	p = append(p, unix.SockFilter{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 1, K: linkat}, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW}, unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_USER_NOTIF})
	return p, nil
}
func installListener() (int, error) {
	p, e := filterProgram()
	if e != nil {
		return -1, e
	}
	prog := unix.SockFprog{Len: uint16(len(p)), Filter: &p[0]}
	if e = unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); e != nil {
		return -1, e
	}
	fd, _, n := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_NEW_LISTENER, uintptr(unsafe.Pointer(&prog)))
	runtime.KeepAlive(p)
	if n != 0 {
		return -1, n
	}
	return int(fd), nil
}
func uvStage(args []string) int {
	if len(args) < 2 {
		return uvError(errors.New("invalid uv stage"))
	}
	runtime.LockOSThread()
	unix.CloseOnExec(3)
	fd, e := installListener()
	if errors.Is(e, unix.EBUSY) {
		// Parent bounds this potentially blocked syscall by killing the stage after
		// three seconds. Probe on this exact locked thread, then exec on it.
		e = unix.Linkat(unix.AT_FDCWD, "", unix.AT_FDCWD, probeTarget, 0)
		if e != nil {
			return uvError(fmt.Errorf("existing seccomp listener did not confirm agentbox probe: %w", e))
		}
		e = unix.Sendmsg(3, []byte{'N'}, nil, nil, 0)
	} else if e == nil {
		e = unix.Sendmsg(3, []byte{'L'}, unix.UnixRights(fd), nil, 0)
		unix.Close(fd)
	}
	if e != nil {
		return uvError(fmt.Errorf("cannot install uv listener: %w", e))
	}
	unix.Close(3)
	// args[0] is the pinned executable, args[1] is the original argv[0].
	if e = unix.Exec(args[0], args[1:], os.Environ()); e != nil {
		return uvError(e)
	}
	return 0
}
func receiveListener(fd int, timeout time.Duration) (int, error) {
	p := make([]byte, 1)
	oob := make([]byte, unix.CmsgSpace(4))
	deadline := time.Now().Add(timeout)
	var n, o int
	var e error
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return -1, errors.New("listener probe timed out")
		}
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		_, e = unix.Poll(poll, int(remaining.Milliseconds())+1)
		if errors.Is(e, unix.EINTR) {
			continue
		}
		if e != nil {
			return -1, e
		}
		n, o, _, _, e = unix.Recvmsg(fd, p, oob, unix.MSG_DONTWAIT)
		if errors.Is(e, unix.EINTR) || errors.Is(e, unix.EAGAIN) {
			continue
		}
		if e != nil {
			return -1, e
		}
		break
	}
	if n != 1 {
		return -1, errors.New("uv stage exited before listener handshake")
	}
	if p[0] == 'N' {
		return -1, nil
	}
	if p[0] != 'L' {
		return -1, errors.New("invalid listener handshake")
	}
	msgs, e := unix.ParseSocketControlMessage(oob[:o])
	if e != nil {
		return -1, e
	}
	var fds []int
	for _, m := range msgs {
		rights, err := unix.ParseUnixRights(&m)
		if err != nil {
			return -1, err
		}
		fds = append(fds, rights...)
	}
	if len(fds) != 1 {
		for _, f := range fds {
			unix.Close(f)
		}
		return -1, errors.New("listener handshake must contain one fd")
	}
	unix.CloseOnExec(fds[0])
	return fds[0], nil
}
func readCString(pid uint32, addr uint64) (string, error) {
	f, e := os.Open(fmt.Sprintf("/proc/%d/mem", pid))
	if e != nil {
		return "", e
	}
	defer f.Close()
	var out []byte
	for len(out) < 4096 {
		// Never read across a page boundary: a valid C string can end at the last
		// byte of a readable page next to an unmapped page.
		size := min(256, 4096-len(out), 4096-int(addr%4096))
		b := make([]byte, size)
		n, e := f.ReadAt(b, int64(addr))
		if i := bytes.IndexByte(b[:n], 0); i >= 0 {
			return string(append(out, b[:i]...)), nil
		}
		out = append(out, b[:n]...)
		addr += uint64(n)
		if e != nil {
			return "", e
		}
	}
	return "", unix.ENAMETOOLONG
}
func syscallPaths(n notification) (src, dst string, sd, dd, flags int, e error) {
	a := n.Data.Args
	linkat := int32(265)
	link := int32(86)
	if runtime.GOARCH == "arm64" {
		linkat = 37
		link = -1
	}
	var sp, dp uint64
	if n.Data.Nr == linkat {
		sd = int(int32(a[0]))
		sp = a[1]
		dd = int(int32(a[2]))
		dp = a[3]
		flags = int(a[4])
	} else if n.Data.Nr == link {
		sd = unix.AT_FDCWD
		dd = unix.AT_FDCWD
		sp = a[0]
		dp = a[1]
	} else {
		e = unix.ENOSYS
		return
	}
	src, e = readCString(n.PID, sp)
	if e != nil {
		return
	}
	dst, e = readCString(n.PID, dp)
	return
}
func isProbe(n notification, src, dst string, sd, dd, flags int) bool {
	nr := int32(265)
	if runtime.GOARCH == "arm64" {
		nr = 37
	}
	return n.Data.Nr == nr && sd == unix.AT_FDCWD && dd == unix.AT_FDCWD && src == "" && dst == probeTarget && flags == 0
}
func absoluteTracePath(pid uint32, dirfd int, p string) (string, error) {
	if p == "" {
		return "", unix.ENOENT
	}
	if filepath.IsAbs(p) {
		return p, nil
	}
	proc := fmt.Sprintf("/proc/%d/cwd", pid)
	if dirfd != unix.AT_FDCWD {
		proc = fmt.Sprintf("/proc/%d/fd/%d", pid, dirfd)
	}
	base, e := os.Readlink(proc)
	if e != nil {
		return "", e
	}
	// Keep symlink/.. ordering intact until target parents are resolved.
	return strings.TrimSuffix(base, "/") + "/" + p, nil
}

func canonicalTarget(p string) (string, error) {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return "", unix.EINVAL
	}
	base := p[i+1:]
	if base == "" || base == "." || base == ".." {
		return "", unix.EINVAL
	}
	parent := p[:i]
	if parent == "" {
		parent = "/"
	}
	parent, e := filepath.EvalSymlinks(parent)
	if e != nil {
		return "", e
	}
	return filepath.Join(parent, base), nil
}
func notifValid(fd int, id uint64) bool {
	return ioctl(fd, unix.SECCOMP_IOCTL_NOTIF_ID_VALID, unsafe.Pointer(&id)) == nil
}
func handleNotification(fd int, n notification, c *linkagent.Client, warn func(string)) error {
	src, dst, sd, dd, flags, e := syscallPaths(n)
	resp := notificationResponse{ID: n.ID}
	if e == nil && isProbe(n, src, dst, sd, dd, flags) {
		if notifValid(fd, n.ID) {
			return ioctl(fd, unix.SECCOMP_IOCTL_NOTIF_SEND, unsafe.Pointer(&resp))
		}
		return nil
	}
	if e == nil {
		src, e = absoluteTracePath(n.PID, sd, src)
	}
	if e == nil {
		dst, e = absoluteTracePath(n.PID, dd, dst)
	}
	cache := e == nil && strings.HasPrefix(src, uvcache.GuestMerged+"/")
	if cache {
		dst, e = canonicalTarget(dst)
	}
	if !notifValid(fd, n.ID) {
		return nil
	}
	if e != nil {
		resp.Error = -int32(linkErrno(e))
	} else if !cache || dst == uvcache.GuestMerged || strings.HasPrefix(dst, uvcache.GuestMerged+"/") {
		resp.Flags = unix.SECCOMP_USER_NOTIF_FLAG_CONTINUE
	} else {
		a, err := c.Link(linkagent.Request{Source: strings.TrimPrefix(src, uvcache.GuestMerged+"/"), Target: dst, Flags: flags})
		if err != nil {
			return fmt.Errorf("link agent connection lost: %w", err)
		}
		resp.Error = -int32(a.Errno)
		if a.Errno != 0 {
			warn(fmt.Sprintf("%s: target %s (errno %d); uv may copy this wheel", a.Category, filepath.Dir(dst), a.Errno))
		}
	}
	e = ioctl(fd, unix.SECCOMP_IOCTL_NOTIF_SEND, unsafe.Pointer(&resp))
	if errors.Is(e, unix.ENOENT) {
		return nil
	}
	return e
}
func linkErrno(e error) int {
	var n syscall.Errno
	if errors.As(e, &n) {
		return int(n)
	}
	return int(unix.EFAULT)
}

// Exercise the same handshake, seccomp installation and inherited-listener
// probe as a uv invocation, without running uv or changing the cache.
func checkUV() int {
	return superviseUV("/bin/true", []string{"true"}, linkagent.GuestSocket, 3*time.Second)
}

func runUV(role string, args []string) int {
	if role == "uv" {
		if q, from, ok, e := pythonCommand(args); ok {
			if e != nil {
				fmt.Fprintf(os.Stderr, "agentbox: %v\n", e)
				return 2
			}
			if from != "" {
				fmt.Fprintf(os.Stderr, "agentbox: Python versions from %s: %s\n", from, strings.Join(q.Versions, " "))
			}
			// The host link agent runs host uv into the host directory that this
			// container mounts read-only; its output and exit code are forwarded.
			code, e := linkagent.InstallPython(linkagent.GuestSocket, q, os.Stdout, os.Stderr)
			if e != nil {
				return uvError(e)
			}
			return code
		}
	}
	target, e := uvExecutable(role)
	if e != nil {
		return uvError(e)
	}
	return superviseUV(target, append([]string{os.Args[0]}, args...), linkagent.GuestSocket, 3*time.Second)
}
func superviseUV(target string, argv []string, socket string, timeout time.Duration) int {
	// Connect and negotiate before any uv code runs, even for nested invocations.
	health, e := linkagent.Dial(socket)
	if e != nil {
		return uvError(e)
	}
	defer health.Close()
	pair, e := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if e != nil {
		return uvError(e)
	}
	parent := os.NewFile(uintptr(pair[0]), "listener-parent")
	child := os.NewFile(uintptr(pair[1]), "listener-child")
	defer parent.Close()
	self, e := os.Executable()
	if e != nil {
		child.Close()
		return uvError(e)
	}
	cmd := exec.Command(self, append([]string{"--uv-stage", target}, argv...)...)
	cmd.ExtraFiles = []*os.File{child}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	// SIGINT and SIGQUIT already reach the whole foreground process group; consume
	// them so the launcher keeps servicing the listener. SIGTSTP keeps its default
	// action: the launcher stops with uv and both resume on SIGCONT.
	defer signal.Reset(syscall.SIGINT, syscall.SIGQUIT)
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	if e = cmd.Start(); e != nil {
		child.Close()
		return uvError(e)
	}
	child.Close()
	done := make(chan struct{})
	var notificationWorkers sync.WaitGroup
	listenerFD := -1
	defer func() {
		close(done)
		notificationWorkers.Wait()
		if listenerFD >= 0 {
			unix.Close(listenerFD)
		}
	}()
	go func() {
		for {
			select {
			case s := <-sigs:
				if s != syscall.SIGINT && s != syscall.SIGQUIT {
					cmd.Process.Signal(s)
				}
			case <-done:
				return
			}
		}
	}()
	// Bound startup even when an inherited foreign listener never replies.
	fd, e := receiveListener(pair[0], timeout)
	if e != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return uvError(fmt.Errorf("listener handshake/probe timeout or failure: %w", e))
	}
	listenerFD = fd
	fatal := make(chan error, 1)
	fail := func(e error) {
		select {
		case fatal <- e:
			cmd.Process.Kill()
		default:
		}
	}
	// A heartbeat detects a daemon which dies between link calls, too.
	go func() {
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				if e := health.Ping(); e != nil {
					fail(e)
					return
				}
			}
		}
	}()
	var warnMu sync.Mutex
	warned := map[string]bool{}
	warn := func(s string) {
		category := strings.SplitN(s, ":", 2)[0]
		warnMu.Lock()
		defer warnMu.Unlock()
		if !warned[category] {
			warned[category] = true
			fmt.Fprintln(os.Stderr, "uv-link: "+s)
		}
	}
	if fd >= 0 {
		// A fixed pool handles parallel uv installation. No worker pins an OS
		// thread; nonblocking notification receives use poll and ordinary goroutines.
		if e = unix.SetNonblock(fd, true); e != nil {
			fail(e)
		}
		jobs := make(chan notification, 32)
		for i := 0; i < 8; i++ {
			notificationWorkers.Add(1)
			go func() {
				defer notificationWorkers.Done()
				client, e := linkagent.Dial(socket)
				if e != nil {
					fail(e)
					return
				}
				defer client.Close()
				go func() {
					select {
					case <-done:
						client.Close()
					}
				}()
				for {
					select {
					case <-done:
						return
					case n, ok := <-jobs:
						if !ok {
							return
						}
						if e = handleNotification(fd, n, client, warn); e != nil {
							fail(e)
							return
						}
					}
				}
			}()
		}
		notificationWorkers.Add(1)
		go func() {
			defer notificationWorkers.Done()
			defer close(jobs)
			for {
				select {
				case <-done:
					return
				default:
				}
				poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
				_, pe := unix.Poll(poll, 100)
				if errors.Is(pe, unix.EINTR) {
					continue
				}
				if pe != nil {
					fail(pe)
					return
				}
				if poll[0].Revents&unix.POLLIN == 0 {
					continue
				}
				var n notification
				e := ioctl(fd, unix.SECCOMP_IOCTL_NOTIF_RECV, unsafe.Pointer(&n))
				if errors.Is(e, unix.EAGAIN) || errors.Is(e, unix.EINTR) || errors.Is(e, unix.ENOENT) {
					time.Sleep(time.Millisecond)
					continue
				}
				if e != nil {
					select {
					case <-done:
						return
					default:
						fail(e)
						return
					}
				}
				select {
				case jobs <- n:
				case <-done:
					return
				}
			}
		}()
	}
	e = cmd.Wait()
	select {
	case err := <-fatal:
		return uvError(err)
	default:
	}
	if e == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(e, &exit) {
		st := exit.Sys().(syscall.WaitStatus)
		if st.Signaled() {
			signal.Reset(st.Signal())
			syscall.Kill(os.Getpid(), st.Signal())
			return 128 + int(st.Signal())
		}
		return exit.ExitCode()
	}
	return uvError(e)
}
