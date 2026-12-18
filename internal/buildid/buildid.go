// Package buildid identifies the agentbox executable a process runs, so a
// long-running helper (link agent, per-container reaper) started by an
// earlier install can be told apart from the binary now installed.
//
// An ID is the file identity of the executable (device, inode, size,
// modification time), not a version string: development builds of one
// version differ, and replacing the file always changes the ID.
package buildid

import (
	"fmt"
	"io/fs"
	"os"
)

// Running identifies the executable this process was started from. It
// stays fixed after the file on disk is replaced. "" when unknown.
func Running() string { return running() }

// OnDisk identifies the file now at this process's executable path; it
// differs from Running once an install replaced the binary. "" when the
// path is gone or unreadable.
func OnDisk() string {
	p, err := os.Executable()
	if err != nil {
		return ""
	}
	fi, err := os.Stat(p)
	if err != nil {
		return ""
	}
	return key(fi)
}

func key(fi fs.FileInfo) string {
	return fmt.Sprintf("%s:%d:%d", fileID(fi), fi.Size(), fi.ModTime().UnixNano())
}
