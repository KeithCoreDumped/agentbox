//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"syscall"

	"github.com/KeithCoreDumped/agentbox/internal/tunnel"
)

// sshBridge implements `--ssh-bridge NAME`, the OpenSSH ProxyCommand
// written by the tunnel (docs/plans/261216-ssh-bridge.md §5.1). Failures
// exit 255 like ssh itself.
func sshBridge(name string) int {
	return bridgeStdio(tunnel.BridgeSocket, name, os.Stdin, os.Stdout, os.Stderr)
}

func bridgeStdio(socket, name string, stdin io.Reader, stdout, stderr io.Writer) int {
	c, e := tunnel.DialBridge(socket, name)
	var refused tunnel.BridgeError
	switch {
	case errors.Is(e, fs.ErrNotExist) || errors.Is(e, syscall.ECONNREFUSED):
		fmt.Fprintln(stderr, "agentbox: ssh bridge is not running in this container; ask the user to start a session or run: agentbox exec")
		return 255
	case errors.As(e, &refused):
		fmt.Fprintln(stderr, string(refused))
		return 255
	case e != nil:
		fmt.Fprintf(stderr, "agentbox: ssh bridge: %v\n", e)
		return 255
	}
	defer c.Close()
	go func() {
		io.Copy(c, stdin)
		c.(*net.UnixConn).CloseWrite()
	}()
	io.Copy(stdout, c)
	return 0
}
