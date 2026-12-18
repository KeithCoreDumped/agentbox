package buildid

import "os"

// running stats /proc/self/exe, which keeps naming the started file even
// after the path was replaced or removed.
func running() string {
	fi, err := os.Stat("/proc/self/exe")
	if err != nil {
		return ""
	}
	return key(fi)
}
