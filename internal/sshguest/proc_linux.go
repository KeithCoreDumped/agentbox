//go:build linux

package sshguest

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// procRoot is /proc; a var so tests could redirect it.
var procRoot = "/proc"

type procStat struct {
	pid, ppid, pgid int
	state           byte
}

// readStat parses /proc/<pid>/stat. comm may contain spaces and
// parentheses, so fields are taken after the last ')'.
func readStat(pid int) (procStat, bool) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return procStat{}, false
	}
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return procStat{}, false
	}
	f := strings.Fields(string(b[i+1:]))
	if len(f) < 3 || len(f[0]) == 0 {
		return procStat{}, false
	}
	ppid, err1 := strconv.Atoi(f[1])
	pgid, err2 := strconv.Atoi(f[2])
	if err1 != nil || err2 != nil {
		return procStat{}, false
	}
	return procStat{pid: pid, ppid: ppid, pgid: pgid, state: f[0][0]}, true
}

// allStats snapshots every process visible in procRoot.
func allStats() map[int]procStat {
	out := map[int]procStat{}
	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return out
	}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if st, ok := readStat(pid); ok {
			out[pid] = st
		}
	}
	return out
}

// liveDescendants lists non-zombie processes whose parent chain reaches
// root (root itself is not listed).
func liveDescendants(root int) []procStat {
	stats := allStats()
	var out []procStat
	for pid, st := range stats {
		if pid == root || st.state == 'Z' || st.state == 'X' {
			continue
		}
		cur := st.ppid
		for hops := 0; cur > 1 && hops < 4096; hops++ {
			if cur == root {
				out = append(out, st)
				break
			}
			p, ok := stats[cur]
			if !ok {
				break
			}
			cur = p.ppid
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pid < out[j].pid })
	return out
}

// alive reports whether pid exists and is not a zombie.
func alive(pid int) bool {
	st, ok := readStat(pid)
	return ok && st.state != 'Z' && st.state != 'X'
}

// cmdline renders /proc/<pid>/cmdline space-separated, falling back to
// "[comm]" for kernel threads or processes mid-exec.
func cmdline(pid int) string {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cmdline"))
	if err == nil {
		s := strings.TrimRight(string(bytes.ReplaceAll(b, []byte{0}, []byte{' '})), " ")
		if s != "" {
			return s
		}
	}
	c, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "comm"))
	if err != nil {
		return "?"
	}
	return "[" + strings.TrimSpace(string(c)) + "]"
}

// isSessionHelper reports whether pid is a live session helper, so a
// stale pid file never makes us signal an unrelated process.
func isSessionHelper(pid int) bool {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cmdline"))
	if err != nil || !alive(pid) {
		return false
	}
	for _, a := range bytes.Split(b, []byte{0}) {
		if string(a) == SessionFlag {
			return true
		}
	}
	return false
}

func reapZombies() {
	for {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil || pid <= 0 {
			return
		}
	}
}

var signalNames = map[syscall.Signal]string{
	syscall.SIGABRT: "ABRT", syscall.SIGALRM: "ALRM", syscall.SIGFPE: "FPE",
	syscall.SIGHUP: "HUP", syscall.SIGILL: "ILL", syscall.SIGINT: "INT",
	syscall.SIGKILL: "KILL", syscall.SIGPIPE: "PIPE", syscall.SIGQUIT: "QUIT",
	syscall.SIGSEGV: "SEGV", syscall.SIGTERM: "TERM", syscall.SIGUSR1: "USR1",
	syscall.SIGUSR2: "USR2",
}

func signalByName(name string) (syscall.Signal, bool) {
	for s, n := range signalNames {
		if n == name {
			return s, true
		}
	}
	return 0, false
}
