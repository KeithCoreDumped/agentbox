package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/fslock"
)

// ErrInterrupted reports a download or lock wait cancelled by the user. No
// partial version is published; the next invocation retries.
var ErrInterrupted = errors.New("tool download interrupted")

// MirrorHint is the recovery guidance for network failures and stalls.
const MirrorHint = "configure HTTPS_PROXY/HTTP_PROXY (NO_PROXY for exceptions) or [tools.mirrors] github, claude, npm in config.toml, then retry"

// networkError marks a failed request or transfer; the message never
// contains the URL, which may carry mirror credentials or query tokens.
type networkError struct{ msg string }

func (e *networkError) Error() string { return e.msg }

// IsNetwork reports whether err came from the download transport.
func IsNetwork(err error) bool {
	var n *networkError
	return errors.As(err, &n)
}

// Intervals are variables so tests can observe periodic progress quickly.
var (
	progressInterval = 5 * time.Second
	stallAfter       = 15 * time.Second
	lockPoll         = 200 * time.Millisecond
)

// progress writes download status to stderr-like writers. Every line names
// only the tool, version and host; URLs are never printed.
type progress struct {
	mu      sync.Mutex
	w       io.Writer
	name    string
	version string
}

func newProgress(w io.Writer, name, version string) *progress {
	if w == nil {
		w = io.Discard
	}
	return &progress{w: w, name: name, version: version}
}

func (p *progress) printf(format string, a ...any) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprintf(p.w, "agentbox: "+format+"\n", a...)
}

func (p *progress) label() string {
	if p.version == "" {
		return p.name
	}
	return p.name + " " + p.version
}

// host is the display form of a download location: host name only, without
// user info, path or query.
func host(location string) string {
	u, err := url.Parse(location)
	if err != nil || u.Host == "" {
		return "download source"
	}
	return u.Hostname()
}

// transfer tracks one request: bytes received, the expected size and the
// time of the last data, reported periodically until stop is called.
type transfer struct {
	p        *progress
	host     string
	what     string
	start    time.Time
	received atomic.Int64
	total    atomic.Int64
	last     atomic.Int64 // UnixNano of the last data (or of the start)
	done     chan struct{}
	wg       sync.WaitGroup
}

func (p *progress) begin(location, what string) *transfer {
	t := &transfer{p: p, host: host(location), what: what, start: time.Now(), done: make(chan struct{})}
	t.total.Store(-1)
	t.last.Store(t.start.UnixNano())
	if p == nil {
		return t
	}
	p.printf("downloading %s %s from %s", p.label(), what, t.host)
	t.wg.Add(1)
	go t.report()
	return t
}

func (t *transfer) report() {
	defer t.wg.Done()
	tick := time.NewTicker(progressInterval)
	defer tick.Stop()
	for {
		select {
		case <-t.done:
			return
		case now := <-tick.C:
			idle := now.Sub(time.Unix(0, t.last.Load()))
			if idle >= stallAfter {
				t.p.printf("%s: no data from %s for %s; still waiting. Press Ctrl-C to abort, then %s", t.p.label(), t.host, idle.Round(time.Second), MirrorHint)
				continue
			}
			got := t.received.Load()
			elapsed := now.Sub(t.start).Seconds()
			rate := ""
			if elapsed > 0 {
				rate = fmt.Sprintf(" (%s/s)", size(int64(float64(got)/elapsed)))
			}
			if total := t.total.Load(); total > 0 {
				t.p.printf("%s: received %s of %s%s", t.p.label(), size(got), size(total), rate)
			} else {
				t.p.printf("%s: received %s%s", t.p.label(), size(got), rate)
			}
		}
	}
}

func (t *transfer) wrap(r io.Reader) io.Reader { return &countingReader{r: r, t: t} }

func (t *transfer) stop() {
	if t.p == nil {
		return
	}
	close(t.done)
	t.wg.Wait()
}

type countingReader struct {
	r io.Reader
	t *transfer
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	if n > 0 {
		c.t.received.Add(int64(n))
		c.t.last.Store(time.Now().UnixNano())
	}
	return n, err
}

func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// waitLock takes a per-tool lock. While another process holds it (usually a
// concurrent download), it reports periodically and stays cancellable.
func waitLock(ctx context.Context, path string, p *progress) (func() error, error) {
	unlock, ok, err := fslock.TryLock(path)
	if err != nil || ok {
		return unlock, err
	}
	p.printf("waiting for another agentbox process preparing %s; press Ctrl-C to abort", p.name)
	start := time.Now()
	reported := start
	tick := time.NewTicker(lockPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ErrInterrupted
		case now := <-tick.C:
			if unlock, ok, err = fslock.TryLock(path); err != nil || ok {
				return unlock, err
			}
			if now.Sub(reported) >= progressInterval {
				reported = now
				p.printf("still waiting for another agentbox process preparing %s (%s)", p.name, now.Sub(start).Round(time.Second))
			}
		}
	}
}
