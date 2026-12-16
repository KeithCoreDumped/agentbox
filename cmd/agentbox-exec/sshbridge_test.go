//go:build darwin || linux

package main

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeBridge answers one client with reply, then echoes until EOF.
func fakeBridge(t *testing.T, reply string) string {
	dir, e := os.MkdirTemp("/tmp", "abxb")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "b.sock")
	l, e := net.Listen("unix", sock)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		c, e := l.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		if name, _ := r.ReadString('\n'); name != "gpu\n" {
			return
		}
		c.Write([]byte(reply))
		io.Copy(c, r)
	}()
	return sock
}

func TestBridgeStdio(t *testing.T) {
	var out, errb bytes.Buffer
	if code := bridgeStdio(filepath.Join(t.TempDir(), "none.sock"), "gpu", strings.NewReader(""), &out, &errb); code != 255 || !strings.Contains(errb.String(), "ssh bridge is not running in this container") {
		t.Fatalf("missing socket: %d %q", code, errb.String())
	}
	errb.Reset()
	if code := bridgeStdio(fakeBridge(t, "err not authorized: ask the user\n"), "gpu", strings.NewReader(""), &out, &errb); code != 255 || errb.String() != "not authorized: ask the user\n" {
		t.Fatalf("refusal: %d %q", code, errb.String())
	}
	errb.Reset()
	if code := bridgeStdio(fakeBridge(t, "ok\n"), "gpu", strings.NewReader("ping"), &out, &errb); code != 0 || out.String() != "ping" || errb.Len() != 0 {
		t.Fatalf("ok: %d %q %q", code, out.String(), errb.String())
	}
}
