package container

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckLegacyResolvConf(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	legacy := Info{Name: "ws", Labels: map[string]string{LabelNetwork: "proxy"}}
	dir := legacy.RunDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	resolv := filepath.Join(dir, "resolv.conf")
	if err := os.WriteFile(resolv, []byte("nameserver 198.51.100.2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkLegacyResolvConf(legacy); err != nil {
		t.Fatalf("regular file rejected: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Remove(resolv)
	if err := os.Symlink(outside, resolv); err != nil {
		t.Fatal(err)
	}
	err := checkLegacyResolvConf(legacy)
	if err == nil || !strings.Contains(err.Error(), "resolv.conf is not a regular file") || strings.Contains(err.Error(), outside) {
		t.Fatalf("planted link: %v", err)
	}
	split := Info{Name: "ws", Labels: map[string]string{LabelNetwork: "proxy", LabelRunLayout: RunLayoutSplit}}
	if err := checkLegacyResolvConf(split); err != nil {
		t.Fatalf("split layout keeps resolv.conf host-only: %v", err)
	}
}
