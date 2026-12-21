package container

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/buildid"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"
)

const keeperFDEnv = "AGENTBOX_PROXY_KEEPER_FD"

func keeperSocket() string { return filepath.Join(paths.ProxyDir(), "keeper.sock") }
func keeperClient() *http.Client {
	return &http.Client{Timeout: time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", keeperSocket())
	}}}
}
func proxyKeeperReady(digest string) bool {
	held, e := fslock.Held(filepath.Join(paths.ProxyDir(), "keeper.lock"))
	if e != nil || !held {
		return false
	}
	client := keeperClient()
	defer client.CloseIdleConnections()
	r, e := client.Get("http://keeper/health")
	if e != nil {
		return false
	}
	defer r.Body.Close()
	var a proxy.Active
	return json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&a) == nil && a.Digest == digest && a.Status == "ready"
}
func stopProxyKeeper() error {
	held, e := fslock.Held(filepath.Join(paths.ProxyDir(), "keeper.lock"))
	if e != nil || !held {
		return e
	}
	client := keeperClient()
	defer client.CloseIdleConnections()
	resp, e := client.Post("http://keeper/stop", "application/octet-stream", nil)
	if e != nil {
		return fmt.Errorf("cannot stop proxy keeper via its control socket")
	}
	resp.Body.Close()
	for i := 0; i < 100; i++ {
		held, e = fslock.Held(filepath.Join(paths.ProxyDir(), "keeper.lock"))
		if e != nil {
			return e
		}
		if !held {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("proxy keeper stop timeout")
}

// spawnProxyKeeper hands the held singleton lock to the detached spawn chain.
// Tests replace this function to avoid executing the test binary.
var spawnProxyKeeper = func(f *os.File) error {
	self, e := buildid.Self()
	if e != nil {
		return e
	}
	path := filepath.Join(paths.ProxyDir(), "keeper.log")
	if fi, e := os.Stat(path); e == nil && fi.Size() > 4<<20 {
		_ = os.Remove(path + ".1")
		_ = os.Rename(path, path+".1")
	}
	out, e := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer out.Close()
	cmd := exec.Command(self, "__proxy-keeper-spawn")
	cmd.SysProcAttr = platform.DetachAttr()
	cmd.ExtraFiles = []*os.File{f}
	cmd.Env = append(os.Environ(), keeperFDEnv+"=3")
	cmd.Stdout = out
	cmd.Stderr = out
	if e = cmd.Start(); e != nil {
		return e
	}
	return cmd.Process.Release()
}

func ensureProxyKeeper(s proxy.Snapshot) error {
	if proxyKeeperReady(s.Digest) {
		return nil
	}
	f, acquired, e := fslock.TryLockFile(filepath.Join(paths.ProxyDir(), "keeper.lock"))
	if e != nil {
		return e
	}
	if acquired {
		defer f.Close()
		if e = spawnProxyKeeper(f); e != nil {
			return e
		}
	}
	for i := 0; i < 100; i++ {
		if proxyKeeperReady(s.Digest) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("proxy keeper readiness timeout; check relay_port/gateway.port and keeper.log")
}
func ProxyKeeperSpawn() int {
	if os.Getenv(keeperFDEnv) != "3" {
		return 1
	}
	f := os.NewFile(3, "keeper.lock")
	defer f.Close()
	self, e := buildid.Self()
	if e != nil {
		return 1
	}
	cmd := exec.Command(self, "__proxy-keeper")
	cmd.ExtraFiles = []*os.File{f}
	cmd.Env = os.Environ()
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if e = cmd.Start(); e != nil {
		return 1
	}
	runtime.KeepAlive(f)
	return 0
}
func RunProxyKeeper() int {
	var f *os.File
	if os.Getenv(keeperFDEnv) == "3" {
		f = os.NewFile(3, "keeper.lock")
	} else {
		var ok bool
		var e error
		f, ok, e = fslock.TryLockFile(filepath.Join(paths.ProxyDir(), "keeper.lock"))
		if e != nil || !ok {
			return 1
		}
	}
	defer f.Close()
	log.SetOutput(keeperLog{path: filepath.Join(paths.ProxyDir(), "keeper.log"), limit: 4 << 20})
	a, s, e := proxy.LoadActive(paths.ProxyDir())
	if e != nil || a.Status == "failed" {
		log.Print("keeper: active version unavailable")
		return 1
	}
	store := proxy.NewStore(paths.ProxyDir())
	store.Clear()
	defer store.Clear()
	done := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(done) }) }
	defer finish()
	var listeners []net.Listener
	defer func() {
		for _, l := range listeners {
			l.Close()
		}
		_ = os.Remove(keeperSocket())
	}()
	// All listeners bind before publishing readiness.
	if s.Config.NeedsRelay() {
		u, _ := s.Config.Upstream()
		l, e := net.Listen("tcp", net.JoinHostPort(s.Config.KeeperIP(), strconv.Itoa(s.Config.Host.RelayPort)))
		if e != nil {
			log.Print("keeper: relay bind failed")
			return 1
		}
		listeners = append(listeners, l)
		go serveRelay(l, s.Config.EgressIP(), u.Host, done)
	}
	var gwServer *http.Server
	if s.Config.Gateway.Enable {
		l, e := net.Listen("tcp", net.JoinHostPort(s.Config.KeeperIP(), strconv.Itoa(s.Config.Gateway.Port)))
		if e != nil {
			log.Print("keeper: gateway bind failed")
			return 1
		}
		listeners = append(listeners, l)
		mix, _ := url.Parse("http://" + net.JoinHostPort(s.Config.EgressIP(), "7891"))
		transport := &http.Transport{Proxy: http.ProxyURL(mix), DialContext: (&net.Dialer{Timeout: 10 * time.Second}).DialContext, TLSHandshakeTimeout: 10 * time.Second}
		defer transport.CloseIdleConnections()
		h := proxy.GatewayHandler(store, s.Digest, transport, Running, func(id string, status int) { log.Printf("exec=%s status=%d", id, status) })
		gwServer = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			if host != s.Config.EgressIP() {
				http.Error(w, "forbidden", 403)
				return
			}
			h.ServeHTTP(w, r)
		})}
		go gwServer.Serve(l)
		defer gwServer.Close()
	}
	_ = os.Remove(keeperSocket())
	control, e := net.Listen("unix", keeperSocket())
	if e != nil {
		log.Print("keeper: control bind failed")
		return 1
	}
	if e = os.Chmod(keeperSocket(), 0600); e != nil {
		control.Close()
		return 1
	}
	listeners = append(listeners, control)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" && r.Method == "GET" {
			_ = json.NewEncoder(w).Encode(proxy.Active{Digest: s.Digest, Status: "ready"})
			return
		}
		if r.URL.Path == "/stop" && r.Method == "POST" {
			w.WriteHeader(200)
			finish()
			return
		}
		http.NotFound(w, r)
	})}
	go server.Serve(control)
	defer server.Close()
	log.Print("keeper: ready")
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	idle := time.Time{}
	for {
		select {
		case <-done:
			return 0
		case <-ticker.C:
			store.Sweep(s.Digest, Running)
			running, e := Running(proxyName)
			if e == nil && !running {
				return 0
			}
			if e != nil {
				continue
			}
			ids, e := psIDs("label="+LabelNetwork+"=proxy", "status=running")
			if e != nil {
				continue
			}
			if len(ids) > 0 {
				idle = time.Time{}
				continue
			}
			if idle.IsZero() {
				idle = time.Now()
				continue
			}
			if time.Since(idle) < 30*time.Second {
				continue
			}
			unlock, ok, e := fslock.TryLock(paths.ProxyLock())
			if e != nil || !ok {
				idle = time.Now()
				continue
			}
			ids, e = psIDs("label="+LabelNetwork+"=proxy", "status=running")
			if e == nil && len(ids) == 0 {
				_ = Stop(proxyName)
				_ = unlock()
				return 0
			}
			_ = unlock()
			idle = time.Now()
		}
	}
}
func serveRelay(l net.Listener, source, target string, done <-chan struct{}) {
	for {
		client, e := l.Accept()
		if e != nil {
			return
		}
		host, _, _ := net.SplitHostPort(client.RemoteAddr().String())
		if host != source {
			client.Close()
			continue
		}
		go func() {
			defer func() { _ = recover(); client.Close() }()
			upstream, e := net.DialTimeout("tcp", target, 5*time.Second)
			if e != nil {
				return
			}
			defer upstream.Close()
			closed := make(chan struct{})
			defer close(closed)
			go func() {
				select {
				case <-done:
					client.Close()
					upstream.Close()
				case <-closed:
				}
			}()
			copyDone := make(chan struct{})
			go func() {
				defer close(copyDone)
				_, _ = io.Copy(upstream, client)
				if tcp, ok := upstream.(*net.TCPConn); ok {
					_ = tcp.CloseWrite()
				}
			}()
			_, _ = io.Copy(client, upstream)
			if tcp, ok := client.(*net.TCPConn); ok {
				_ = tcp.CloseWrite()
			}
			<-copyDone
		}()
	}
}
