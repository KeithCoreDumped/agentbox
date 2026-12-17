//go:build darwin || linux

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/KeithCoreDumped/agentbox/internal/fsbaseline"
)

// fsDigest describes the NUL-separated paths on stdin as a JSON array on
// stdout: the host compares the result with the writable-layer baseline
// recorded at creation (internal/fsbaseline). It runs as root.
func fsDigest(in io.Reader, out io.Writer) int {
	paths, err := fsbaseline.DecodePaths(in)
	if err == nil {
		var entries []fsbaseline.Entry
		entries, err = fsbaseline.Describe(paths)
		if err == nil {
			err = json.NewEncoder(out).Encode(entries)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "agentbox-exec: fs-digest:", err)
		return 1
	}
	return 0
}
