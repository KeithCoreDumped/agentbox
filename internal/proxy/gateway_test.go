package proxy

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func registered(t *testing.T, endpoint, style string) (*Store, string, string, func()) {
	t.Helper()
	s := NewStore(filepath.Join(t.TempDir(), "private"))
	release, e := s.SessionLock("managed-test", "exec1")
	if e != nil {
		t.Fatal(e)
	}
	digest := Hash([]byte("active"))
	tokens, e := s.Register(Index{Container: "managed-test", ContainerID: "cid", ExecID: "exec1", Digest: digest}, "codex", "ws", []Credential{{Endpoint: endpoint, Value: "real-private-key", Style: style, Env: "KEY"}})
	if e != nil {
		t.Fatal(e)
	}
	return s, tokens["KEY"], digest, func() { s.Revoke("managed-test", "exec1"); _ = release() }
}
func TestGatewayAuthenticationPathsAndRevocation(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer real-private-key" || r.Header.Get("x-api-key") != "" || r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("incorrect forwarding path or authentication")
		}
		fmt.Fprint(w, "ok")
	}))
	defer backend.Close()
	s, token, digest, revoke := registered(t, backend.URL+"/v1", "bearer")
	defer revoke()
	alive := true
	gate := httptest.NewServer(GatewayHandler(s, digest, http.DefaultTransport, func(string) (bool, error) { return alive, nil }, func(string, int) {}))
	defer gate.Close()
	request := func(tok string) int {
		req, _ := http.NewRequest("GET", gate.URL+"/responses", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("x-api-key", tok)
		req.Header.Set("Proxy-Authorization", "private")
		r, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer r.Body.Close()
		return r.StatusCode
	}
	if code := request(token); code != 200 {
		t.Fatal(code)
	}
	if code := request("wrong"); code != 401 {
		t.Fatal(code)
	}
	alive = false
	if code := request(token); code != 401 {
		t.Fatal("stopped container authorized")
	}
	alive = true
	revoke()
	if code := request(token); code != 401 {
		t.Fatal("revoked token authorized")
	}
}
func TestGatewayHostLockAndIndexSweep(t *testing.T) {
	s, token, digest, revoke := registered(t, "https://example.com/v1", "api-key")
	defer revoke()
	if _, e := s.Lookup(token, digest, func(string) (bool, error) { return false, fmt.Errorf("daemon down") }); e == nil {
		t.Fatal("unknown container status authorized")
	}
	if _, e := s.Lookup(token, Hash([]byte("other")), func(string) (bool, error) { return true, nil }); e == nil {
		t.Fatal("wrong active version authorized")
	}
	path := filepath.Join(s.Root, "gw", Hash([]byte(token))+".json")
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0600 {
		t.Fatal("credential permissions")
	}
	release, e := s.SessionLock("managed-other", "exec2")
	if e != nil {
		t.Fatal(e)
	}
	tokens, e := s.Register(Index{Container: "managed-other", ContainerID: "other", ExecID: "exec2", Digest: digest}, "grok", "ws", []Credential{{Endpoint: "https://example.com", Value: "secret", Style: "bearer", Env: "KEY"}})
	if e != nil {
		t.Fatal(e)
	}
	_ = release()
	s.Sweep(digest, func(string) (bool, error) { return true, nil })
	if _, e := s.Lookup(tokens["KEY"], digest, func(string) (bool, error) { return true, nil }); e == nil {
		t.Fatal("released host lock authorized")
	}
	if s.Count() != 1 {
		t.Fatal("sweep left stale credentials")
	}
	// An unpublished index is cleaned after its lock disappears.
	_ = WriteJSON(s.index("managed-test", "interrupted"), Index{Container: "managed-test", ExecID: "interrupted", ContainerID: "cid", Digest: digest, Hashes: []string{Hash([]byte("unpublished"))}})
	s.Sweep(digest, func(string) (bool, error) { return true, nil })
	if _, e = os.Stat(s.index("managed-test", "interrupted")); !os.IsNotExist(e) {
		t.Fatal("interrupted index retained")
	}
}
func TestGatewayRefusesSymlinkAndAbsoluteURI(t *testing.T) {
	s, token, digest, revoke := registered(t, "https://example.com", "bearer")
	defer revoke()
	path := filepath.Join(s.Root, "gw", Hash([]byte(token))+".json")
	data, _ := os.ReadFile(path)
	target := filepath.Join(t.TempDir(), "secret")
	_ = os.WriteFile(target, data, 0600)
	_ = os.Remove(path)
	_ = os.Symlink(target, path)
	if _, e := s.Lookup(token, digest, func(string) (bool, error) { return true, nil }); e == nil {
		t.Fatal("symlink followed")
	}
	h := GatewayHandler(s, digest, http.DefaultTransport, func(string) (bool, error) { return true, nil }, func(string, int) {})
	req := httptest.NewRequest("GET", "http://external.test/responses", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatal("absolute URI accepted")
	}
}
func TestGatewayWebSocketAndStreaming(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "websocket" {
			conn, rw, e := w.(http.Hijacker).Hijack()
			if e != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			_ = rw.Flush()
			_, _ = io.Copy(conn, conn)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(200 * time.Millisecond)
		_, _ = fmt.Fprint(w, "data: second\n\n")
	}))
	defer backend.Close()
	s, token, digest, revoke := registered(t, backend.URL, "bearer")
	defer revoke()
	gate := httptest.NewServer(GatewayHandler(s, digest, http.DefaultTransport, func(string) (bool, error) { return true, nil }, func(string, int) {}))
	defer gate.Close()
	conn, e := net.Dial("tcp", strings.TrimPrefix(gate.URL, "http://"))
	if e != nil {
		t.Fatal(e)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = fmt.Fprintf(conn, "GET /responses HTTP/1.1\r\nHost: gateway\r\nAuthorization: Bearer %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", token)
	reader := bufio.NewReader(conn)
	resp, e := http.ReadResponse(reader, nil)
	if e != nil || resp.StatusCode != 101 {
		t.Fatalf("upgrade failed: %v", e)
	}
	_, _ = conn.Write([]byte("ping"))
	b := make([]byte, 4)
	if _, e = io.ReadFull(reader, b); e != nil || string(b) != "ping" {
		t.Fatalf("upgrade tunnel failed: %v", e)
	}
	req, _ := http.NewRequest("GET", gate.URL+"/responses", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	started := time.Now()
	r, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Body.Close()
	line, e := bufio.NewReader(r.Body).ReadString('\n')
	if e != nil || line != "data: first\n" || time.Since(started) > 150*time.Millisecond {
		t.Fatalf("stream buffered: %v", e)
	}
}

func TestRevokeRemovesSessionLock(t *testing.T) {
	s, token, digest, revoke := registered(t, "https://example.com/v1", "bearer")
	revoke()
	if _, e := os.Stat(filepath.Join(s.Root, "gw-index", "managed-test", "exec1.lock")); !os.IsNotExist(e) {
		t.Fatalf("session lock left behind: %v", e)
	}
	if _, e := s.Lookup(token, digest, func(string) (bool, error) { return true, nil }); e == nil {
		t.Fatal("revoked token found")
	}
}
