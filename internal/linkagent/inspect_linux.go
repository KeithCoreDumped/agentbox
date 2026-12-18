//go:build linux

package linkagent

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Inspect does not start, replace or register a daemon. It checks the current
// registration and reports filesystem limits and recent per-container failures.
func Inspect(r Registration) ([]string, error) {
	var notes []string
	a, err := call(controlRequest{Op: "status", RunDir: r.RunDir, Registration: r})
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ECONNREFUSED) {
		return notes, ErrNotRunning
	}
	if err != nil {
		return notes, err
	}
	if outdated(a) {
		return notes, ErrOutdated
	}
	if a.Error == ErrNotRegistered.Error() {
		return notes, ErrNotRegistered
	}
	if a.Error != "" {
		return notes, fmt.Errorf("%s", a.Error)
	}
	// RunDir may exceed sockaddr_un.sun_path. Pin the directory and use the
	// short proc-fd alias, just as endpoint creation does.
	fd, err := unix.Open(r.RunDir, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return notes, err
	}
	defer unix.Close(fd)
	c, err := Dial(fmt.Sprintf("/proc/self/fd/%d/%s", fd, SocketName))
	if err != nil {
		return notes, err
	}
	err = c.Ping()
	c.Close()
	if err != nil {
		return notes, err
	}
	var lower unix.Stat_t
	if err := unix.Stat(r.Lower, &lower); err != nil {
		return notes, err
	}
	for _, p := range append([]string{r.Upper}, targetHosts(r.Targets)...) {
		var st unix.Stat_t
		if err := unix.Stat(p, &st); err != nil {
			notes = append(notes, fmt.Sprintf("cannot inspect filesystem of %s: %v", p, err))
		} else if st.Dev != lower.Dev {
			notes = append(notes, fmt.Sprintf("%s and lower are on different filesystems/datasets; hardlink coverage is limited (upper-to-target links require matching filesystems too)", p))
		}
	}
	// Logs belong to the host; bound both input and output. They include rejected
	// guest paths, so the CLI must sanitize them before printing.
	f, err := os.Open(logPath())
	if err == nil {
		defer f.Close()
		if st, e := f.Stat(); e == nil && st.Mode().IsRegular() {
			start := max(int64(0), st.Size()-(64<<10))
			b, _ := io.ReadAll(io.NewSectionReader(f, start, 64<<10))
			var recent, installs []string
			for _, line := range strings.Split(string(b), "\n") {
				if !strings.Contains(line, "container="+strconv.Quote(r.ContainerName)+" ") {
					continue
				}
				if strings.Contains(line, " python-install ") {
					if !pythonInstallSucceeded(line) {
						installs = append(installs, line)
					}
				} else {
					recent = append(recent, line)
				}
			}
			if len(recent) > 5 {
				recent = recent[len(recent)-5:]
			}
			if len(installs) > 5 {
				installs = installs[len(installs)-5:]
			}
			for _, line := range recent {
				notes = append(notes, "recent link failure: "+line)
			}
			for _, line := range installs {
				notes = append(notes, "recent interpreter install failure: "+line)
			}
		}
	}
	return notes, nil
}

// pythonInstallSucceeded matches servePython's audit line for exit 0, no error.
func pythonInstallSucceeded(line string) bool {
	return strings.Contains(line, " exit=0 ") && strings.HasSuffix(strings.TrimSpace(line), `error=""`)
}

func targetHosts(ms []Mapping) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.Host)
	}
	return out
}
