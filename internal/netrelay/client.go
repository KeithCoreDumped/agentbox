package netrelay

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"
)

// watchSkew widens the event window so a daemon clock slightly behind the
// host does not hide an event; replayed events only cost an Inspect.
const watchSkew = 2 * time.Second

// Client forwards dials and listens into one container's network
// namespace. It starts a relay on first use, closes it after IdleTimeout
// without streams or listeners, and replaces it when the target restarts:
// a relay stays in the netns it entered, so a restarted target would
// otherwise be unreachable through it. Streams and listeners of a replaced
// relay fail.
type Client struct {
	Launcher *Launcher
	// IdleTimeout closes an unused relay; zero means DefaultClientIdle,
	// negative keeps it until Close.
	IdleTimeout time.Duration

	mu     sync.Mutex
	sess   *Session
	state  State
	verify bool // the watch ended; check State before reuse
	closed bool
}

// NewClient returns a Client that launches relays with l.
func NewClient(l *Launcher) *Client { return &Client{Launcher: l} }

// Dial connects to host:port from inside the target's network namespace.
func (c *Client) Dial(ctx context.Context, host string, port uint32) (net.Conn, error) {
	var conn net.Conn
	err := c.do(ctx, func(s *Session) (err error) {
		conn, err = s.Dial(ctx, host, port)
		return err
	})
	return conn, err
}

// Listen listens on host:port inside the target's network namespace.
func (c *Client) Listen(ctx context.Context, host string, port uint32) (net.Listener, error) {
	var l net.Listener
	err := c.do(ctx, func(s *Session) (err error) {
		l, err = s.Listen(ctx, host, port)
		return err
	})
	return l, err
}

// do retries once on a fresh relay when the current one ended before
// answering, for example by its own idle exit or a target restart.
func (c *Client) do(ctx context.Context, f func(*Session) error) error {
	for attempt := 0; ; attempt++ {
		s, err := c.session(ctx)
		if err != nil {
			return err
		}
		err = f(s)
		if attempt == 0 && errors.Is(err, ErrSessionClosed) && ctx.Err() == nil {
			continue
		}
		return err
	}
}

// Close stops the relay; later calls fail with net.ErrClosed.
func (c *Client) Close() error {
	c.mu.Lock()
	s := c.sess
	c.sess, c.closed = nil, true
	c.mu.Unlock()
	if s != nil {
		s.Close()
	}
	return nil
}

// Method reports the launch method of the client's launcher.
func (c *Client) Method() Method { return c.Launcher.Method }

func (c *Client) session(ctx context.Context) (*Session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, net.ErrClosed
	}
	if s := c.sess; s != nil {
		select {
		case <-s.Done():
			c.sess = nil
		default:
		}
	}
	if s := c.sess; s != nil && c.verify {
		st, err := Inspect(ctx, c.Launcher.Container)
		if err != nil || !st.Same(c.state) {
			s.Close()
			c.sess = nil
		} else {
			c.verify = false
			c.watch(s, time.Now())
		}
	}
	if c.sess != nil {
		return c.sess, nil
	}
	idle := c.IdleTimeout
	if idle == 0 {
		idle = DefaultClientIdle
	}
	if idle < 0 {
		idle = 0
	}
	since := time.Now()
	s, st, err := c.Launcher.Start(ctx, idle)
	if err != nil {
		return nil, err
	}
	c.sess, c.state, c.verify = s, st, false
	c.watch(s, since)
	return s, nil
}

// watch closes s when the target is no longer the instance it was started
// against; callers hold c.mu.
func (c *Client) watch(s *Session, since time.Time) {
	ctx, cancel := context.WithCancel(context.Background())
	events := Watch(ctx, c.Launcher.Container, since.Add(-watchSkew))
	want := c.state
	go func() {
		defer cancel()
		for {
			select {
			case <-s.Done():
				return
			case _, ok := <-events:
				if !ok {
					c.mu.Lock()
					if c.sess == s {
						c.verify = true
					}
					c.mu.Unlock()
					return
				}
				ictx, icancel := context.WithTimeout(ctx, 30*time.Second)
				st, err := Inspect(ictx, c.Launcher.Container)
				icancel()
				if err != nil || !st.Same(want) {
					s.Close()
					return
				}
			}
		}
	}()
}
