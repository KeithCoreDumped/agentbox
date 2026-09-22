//go:build windows

package main

import (
	"fmt"
	"os"
)

// agentbox-exec only ever runs inside the Linux image; the Windows build
// exists so `go build ./...` keeps working on a Windows host.
func main() {
	fmt.Fprintln(os.Stderr, "agentbox-exec: unsupported on this platform")
	os.Exit(90)
}
