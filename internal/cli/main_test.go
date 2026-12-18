package cli

import (
	"os"
	"strings"
	"testing"
)

// TestMain keeps tests independent of the developer's proxy settings:
// caller loopback proxy variables would make exec paths register real
// proxy forwards through the reaper.
func TestMain(m *testing.M) {
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasSuffix(strings.ToLower(k), "_proxy") {
			os.Unsetenv(k)
		}
	}
	// ssh-proxy would otherwise run the developer's login shell.
	sshProxyLoginPATH = func() string { return "" }
	os.Exit(m.Run())
}
