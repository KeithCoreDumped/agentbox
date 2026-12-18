//go:build !unix

package buildid

import "io/fs"

func fileID(fs.FileInfo) string { return "-" }
