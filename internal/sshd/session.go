package sshd

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
)

type session struct {
	s  *server
	ch ssh.Channel

	mu      sync.Mutex
	req     Request
	started bool
	proc    Process
	done    chan struct{} // closed once the program ended and exit status was sent
}

func (ss *session) process() Process {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.done != nil {
		select {
		case <-ss.done:
			return nil
		default:
		}
	}
	return ss.proc
}

func (ss *session) serve(reqs <-chan *ssh.Request) {
	for req := range reqs {
		ok := false
		var after func()
		switch req.Type {
		case "env":
			var p struct{ Name, Value string }
			if ssh.Unmarshal(req.Payload, &p) == nil && p.Name != "" && !strings.ContainsAny(p.Name, "=\x00") && !strings.Contains(p.Value, "\x00") {
				ss.mu.Lock()
				if !ss.started {
					ss.req.Env = append(ss.req.Env, [2]string{p.Name, p.Value})
					ok = true
				}
				ss.mu.Unlock()
			}
		case "pty-req":
			var p struct {
				Term                      string
				Cols, Rows, Width, Height uint32
				Modes                     string
			}
			if ssh.Unmarshal(req.Payload, &p) == nil {
				ss.mu.Lock()
				if !ss.started && ss.req.PTY == nil {
					ss.req.PTY = &PTY{Term: p.Term, Cols: p.Cols, Rows: p.Rows, Width: p.Width, Height: p.Height}
					ok = true
				}
				ss.mu.Unlock()
			}
		case "window-change":
			var p struct{ Cols, Rows, Width, Height uint32 }
			if ssh.Unmarshal(req.Payload, &p) == nil {
				ss.mu.Lock()
				if pt := ss.req.PTY; pt != nil {
					pt.Cols, pt.Rows, pt.Width, pt.Height = p.Cols, p.Rows, p.Width, p.Height
					ok = true
				}
				proc := ss.proc
				ss.mu.Unlock()
				if ok && proc != nil {
					ok = proc.Resize(p.Cols, p.Rows, p.Width, p.Height) == nil
				}
			}
		case "shell":
			ok, after = ss.start(Request{})
		case "exec":
			var p struct{ Command string }
			if ssh.Unmarshal(req.Payload, &p) == nil {
				ok, after = ss.start(Request{Command: p.Command})
			}
		case "subsystem":
			var p struct{ Name string }
			if ssh.Unmarshal(req.Payload, &p) == nil && p.Name == "sftp" {
				ok, after = ss.start(Request{Subsystem: p.Name})
			}
		case "signal":
			var p struct{ Name string }
			if ssh.Unmarshal(req.Payload, &p) == nil {
				if proc := ss.process(); proc != nil {
					ok = proc.Signal(p.Name) == nil
				}
			}
		}
		if req.WantReply {
			_ = req.Reply(ok, nil)
		}
		if after != nil {
			go after()
		}
	}
	// The peer closed the channel (or the connection is gone). A
	// program still running is hung up; during a connection teardown
	// the executor's Disconnect does that instead.
	ss.mu.Lock()
	started := ss.started
	ss.mu.Unlock()
	if !started {
		_ = ss.ch.Close()
		return
	}
	if ss.s.transportGone() {
		return
	}
	if proc := ss.process(); proc != nil {
		proc.Hangup()
	}
}

// start launches the program for a shell, exec or subsystem request.
// The returned func runs after the reply.
func (ss *session) start(r Request) (bool, func()) {
	ss.mu.Lock()
	if ss.started {
		ss.mu.Unlock()
		return false, nil
	}
	ss.started = true
	r.Env = ss.req.Env
	if ss.req.PTY != nil && r.Subsystem == "" {
		pt := *ss.req.PTY
		r.PTY = &pt
	}
	ss.done = make(chan struct{})
	ss.mu.Unlock()

	if !ss.s.addSession(ss) {
		close(ss.done)
		return false, nil
	}
	proc, err := ss.s.opts.Executor.Start(ss.s.ctx, r)
	if err != nil {
		ss.s.logf("sshd: start session: %v", err)
		// Reply success and report on stderr: the client shows the
		// message, which a refused request would not.
		return true, func() {
			defer ss.s.removeSession(ss)
			defer close(ss.done)
			fmt.Fprintf(ss.ch.Stderr(), "%s\n", strings.TrimRight(err.Error(), "\n"))
			code := 1
			var ec interface{ ExitCode() int }
			if errors.As(err, &ec) {
				code = ec.ExitCode()
			}
			ss.finish(ExitStatus{Code: code})
		}
	}
	ss.mu.Lock()
	ss.proc = proc
	ss.mu.Unlock()
	return true, func() {
		defer ss.s.removeSession(ss)
		defer close(ss.done)
		ss.run(proc)
	}
}

// run pumps the program's stdio, waits for it, then sends exit-status
// or exit-signal and closes the channel.
func (ss *session) run(p Process) {
	var wg sync.WaitGroup
	pump := func(dst io.Writer, src io.Reader) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
	}
	if out := p.Stdout(); out != nil {
		wg.Add(1)
		go pump(ss.ch, out)
	}
	if errOut := p.Stderr(); errOut != nil {
		wg.Add(1)
		go pump(ss.ch.Stderr(), errOut)
	}
	if in := p.Stdin(); in != nil {
		go func() {
			_, _ = io.Copy(in, ss.ch)
			_ = in.Close()
		}()
	}
	wg.Wait()
	ss.finish(p.Wait())
}

func (ss *session) finish(st ExitStatus) {
	_ = ss.ch.CloseWrite()
	if st.Signal != "" {
		_, _ = ss.ch.SendRequest("exit-signal", false, ssh.Marshal(struct {
			Signal     string
			CoreDumped bool
			Msg, Lang  string
		}{st.Signal, false, "", ""}))
	} else {
		_, _ = ss.ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(st.Code)}))
	}
	_ = ss.ch.Close()
}
