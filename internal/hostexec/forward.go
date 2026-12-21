package hostexec

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
)

type forwarder struct{ e *Exec }

func (x forwarder) Dial(ctx context.Context, host string, port uint32) (net.Conn, error) {
	return x.e.dial(ctx, host, port)
}

func (x forwarder) Listen(ctx context.Context, host string, port uint32) (net.Listener, error) {
	return x.e.listen(ctx, host, port)
}

// checkHost rejects forwarding hosts ssh could misread: empty, starting
// with '-', or containing whitespace, control characters, '[', ']' or
// '/'.
func checkHost(host string) error {
	if host == "" || host[0] == '-' || strings.ContainsAny(host, "[]/") ||
		strings.ContainsFunc(host, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("invalid forwarding host %q", host)
	}
	return nil
}

// joinHostPort is host:port for ssh's forwarding syntax, an IPv6
// address in brackets.
func joinHostPort(host string, port uint32) string {
	p := strconv.FormatUint(uint64(port), 10)
	if strings.Contains(host, ":") {
		return "[" + host + "]:" + p
	}
	return host + ":" + p
}

// dialArgv is ssh -W host:port through the master at sock. -v (which
// overrides ExecArgv's LogLevel=ERROR) makes the client log when the
// master has opened the forwarding, the only sign of success before
// data flows.
func dialArgv(d sshbridge.Dest, sock, host string, port uint32) []string {
	return sshbridge.ExecArgv(d, sock, "-v", "-W", joinHostPort(host, port))
}

// stdioOpened is logged at debug1 by the mux client once the master has
// opened a -W forwarding (mux_client_request_stdio_fwd).
const stdioOpened = "master session id:"

func (e *Exec) dial(ctx context.Context, host string, port uint32) (net.Conn, error) {
	if err := checkHost(host); err != nil {
		return nil, err
	}
	sock, since, renewed, err := e.master(ctx)
	if err != nil {
		return nil, err
	}
	for {
		c, code, diag, err := e.dialOnce(ctx, sock, host, port)
		if err == nil || code < 0 {
			return c, err
		}
		if !renewed && e.retryable(sock, code, []byte(diag)) {
			renewed = true
			if sock, since, err = e.renew(ctx, since); err != nil {
				return nil, err
			}
			continue
		}
		return nil, err
	}
}

// dialOnce runs one ssh -W. On failure it returns ssh's exit code (-1
// when it did not exit on its own) and its non-debug output.
func (e *Exec) dialOnce(ctx context.Context, sock, host string, port uint32) (*stdioConn, int, string, error) {
	argv := dialArgv(e.d, sock, host, port)
	cmd := exec.Command(argv[0], argv[1:]...)
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, -1, "", err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		closeFiles(inR, inW)
		return nil, -1, "", err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		closeFiles(inR, inW, outR, outW)
		return nil, -1, "", err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	closeFiles(inR, outW, errW)
	if err != nil {
		closeFiles(inW, outR, errR)
		return nil, -1, "", err
	}
	c := &stdioConn{e: e, cmd: cmd, in: inW, out: outR, exited: make(chan struct{}),
		remote: addr{"tcp", joinHostPort(host, port)}}
	go func() {
		c.err = cmd.Wait()
		close(c.exited)
	}()

	opened := make(chan struct{})
	var diag strings.Builder
	var diagMu sync.Mutex
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		defer errR.Close()
		sc := bufio.NewScanner(errR)
		sc.Buffer(make([]byte, 4096), 64<<10)
		signalled := false
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "debug") {
				if !signalled && strings.Contains(line, stdioOpened) {
					signalled = true
					close(opened)
				}
				continue
			}
			diagMu.Lock()
			if diag.Len() < 4096 {
				diag.WriteString(line + "\n")
			}
			diagMu.Unlock()
		}
	}()

	select {
	case <-opened:
		e.mu.Lock()
		if e.closed {
			e.mu.Unlock()
			_ = c.Close()
			return nil, -1, "", errors.New("hostexec: closed")
		}
		e.conns[c] = struct{}{}
		e.mu.Unlock()
		return c, 0, "", nil
	case <-c.exited:
		select {
		case <-stderrDone:
		case <-time.After(time.Second):
		}
		_ = c.Close()
		diagMu.Lock()
		msg := diag.String()
		diagMu.Unlock()
		code := exitCode(c.err)
		text := sshbridge.SanitizeLine(strings.TrimSpace(msg), 300)
		if text == "" {
			text = fmt.Sprintf("ssh exited with %d", code)
		}
		return nil, code, msg, fmt.Errorf("connect to %s on host %s: %s", joinHostPort(host, port), e.d, text)
	case <-ctx.Done():
		_ = c.Close()
		return nil, -1, "", fmt.Errorf("connect to %s on host %s: %w", joinHostPort(host, port), e.d, ctx.Err())
	}
}

// stdioConn is an ssh -W client as a net.Conn.
type stdioConn struct {
	e      *Exec
	cmd    *exec.Cmd
	in     *os.File
	out    *os.File
	exited chan struct{}
	err    error
	remote net.Addr
	once   sync.Once
}

func (c *stdioConn) Read(b []byte) (int, error)  { return c.out.Read(b) }
func (c *stdioConn) Write(b []byte) (int, error) { return c.in.Write(b) }

// CloseWrite ends the stream towards the remote service.
func (c *stdioConn) CloseWrite() error { return c.in.Close() }

// Close ends the client: its stdin closed and SIGTERM, SIGKILL after
// clientExitWait.
func (c *stdioConn) Close() error {
	c.once.Do(func() {
		_ = c.in.Close()
		select {
		case <-c.exited:
		default:
			_ = c.cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-c.exited:
			case <-time.After(clientExitWait):
				_ = c.cmd.Process.Kill()
				<-c.exited
			}
		}
		_ = c.out.Close()
		c.e.mu.Lock()
		delete(c.e.conns, c)
		c.e.mu.Unlock()
	})
	return nil
}

func (c *stdioConn) LocalAddr() net.Addr  { return addr{"stdio", "ssh -W"} }
func (c *stdioConn) RemoteAddr() net.Addr { return c.remote }

func (c *stdioConn) SetDeadline(t time.Time) error {
	return errors.Join(c.in.SetWriteDeadline(t), c.out.SetReadDeadline(t))
}
func (c *stdioConn) SetReadDeadline(t time.Time) error  { return c.out.SetReadDeadline(t) }
func (c *stdioConn) SetWriteDeadline(t time.Time) error { return c.in.SetWriteDeadline(t) }

type addr struct{ network, s string }

func (a addr) Network() string { return a.network }
func (a addr) String() string  { return a.s }

// forwardSpec is the -R spec binding host:port on the remote to the
// local unix socket path.
func forwardSpec(host string, port uint32, path string) string {
	return joinHostPort(host, port) + ":" + path
}

func (e *Exec) listen(ctx context.Context, host string, port uint32) (net.Listener, error) {
	if err := checkHost(host); err != nil {
		return nil, err
	}
	path, err := e.socketPath()
	if err != nil {
		return nil, err
	}
	ul, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	spec := forwardSpec(host, port, path)
	sock, since, renewed, err := e.master(ctx)
	var got int
	if err == nil {
		got, err = sshbridge.Forward(ctx, e.d, sock, "-R", spec)
		// A forward request that could not reach the master forwarded
		// nothing; one that did died with the master.
		if err != nil && !renewed && e.masterDown(sock) {
			if sock, _, err = e.renew(ctx, since); err == nil {
				got, err = sshbridge.Forward(ctx, e.d, sock, "-R", spec)
			}
		}
	}
	if err != nil {
		_ = ul.Close()
		return nil, err
	}
	if port == 0 {
		port = uint32(got)
	}
	l := &listener{e: e, ul: ul, spec: spec, sock: sock, addr: listenAddr(host, port), origin: originAddr(host, port)}
	e.mu.Lock()
	closed := e.closed
	if !closed {
		e.lns[l] = struct{}{}
	}
	e.mu.Unlock()
	if closed {
		_ = l.Close()
		return nil, errors.New("hostexec: closed")
	}
	return l, nil
}

func listenAddr(host string, port uint32) net.Addr {
	if ip, err := netip.ParseAddr(host); err == nil {
		return net.TCPAddrFromAddrPort(netip.AddrPortFrom(ip, uint16(port)))
	}
	return addr{"tcp", joinHostPort(host, port)}
}

// originAddr is what accepted connections report as their originator:
// the forwarded address, 127.0.0.1 when that is not an IP address.
func originAddr(host string, port uint32) net.Addr {
	ip, err := netip.ParseAddr(host)
	if err != nil {
		ip = netip.AddrFrom4([4]byte{127, 0, 0, 1})
	}
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(ip, uint16(port)))
}

// listener is a remote forwarding (ssh -O forward -R) whose connections
// arrive on a local unix socket.
type listener struct {
	e    *Exec
	ul   net.Listener
	spec string
	sock string
	addr net.Addr
	// origin is the RemoteAddr of accepted connections.
	origin net.Addr
	once   sync.Once
}

// Accept returns the next connection the master made to the socket.
// Its RemoteAddr is the forwarded address: the originator on the remote
// side is not known here, and clients such as x/crypto/ssh reject a
// forwarded-tcpip channel whose originator is not an IP and port.
func (l *listener) Accept() (net.Conn, error) {
	c, err := l.ul.Accept()
	if err != nil {
		return nil, err
	}
	return forwardedConn{c.(*net.UnixConn), l.origin}, nil
}

// forwardedConn keeps CloseWrite of the unix connection.
type forwardedConn struct {
	*net.UnixConn
	origin net.Addr
}

func (c forwardedConn) RemoteAddr() net.Addr { return c.origin }
func (l *listener) Addr() net.Addr           { return l.addr }

// Close cancels the forwarding with its original spec (the :0: one for
// an allocated port) and removes the socket.
func (l *listener) Close() error {
	var err error
	l.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
		defer cancel()
		err = sshbridge.CancelForward(ctx, l.e.d, l.sock, "-R", l.spec)
		if err != nil {
			l.e.logf("cancel remote forward %s: %v", l.addr, err)
		}
		_ = l.ul.Close()
		l.e.mu.Lock()
		delete(l.e.lns, l)
		l.e.mu.Unlock()
	})
	return err
}
