//go:build darwin || linux

package shim

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/logging"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
)

func noticeEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
}

func sessionNotices(warnings []string) []logging.Notice {
	var out []logging.Notice
	for _, n := range collectNotices(container.Info{}, config.Config{}, nil, false, nil, warnings) {
		if n.Code != "upgrade" {
			out = append(out, n)
		}
	}
	return out
}

func TestOptionalAuxFileSkipsBecomeNotices(t *testing.T) {
	noticeEnv(t)
	base := testutil.CanonicalTempDir(t)
	writable := filepath.Join(base, "workspace")
	outside := filepath.Join(base, "outside-secret-target")
	if err := os.MkdirAll(writable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, []byte("secret-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(writable, "settings.json")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(base, "fifo.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(base, "big.json")
	if err := os.WriteFile(big, make([]byte, auxfiles.MaxFileSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	runDir, err := rundir.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer runDir.Close()
	input := hostinput.New([]string{writable}, nil)
	for _, tc := range []struct{ host, reason string }{
		{escape, "link escapes container-writable path"},
		{fifo, "is not a regular file"},
		{big, "is larger than"},
	} {
		action, _, warn := auxfiles.Snapshot(tc.host, ".config/x/settings.json", runDir, "e1", input)
		if action != auxfiles.ActionNone || warn == "" {
			t.Fatalf("Snapshot(%s) = %v, %q", tc.host, action, warn)
		}
		notices := sessionNotices([]string{auxSkippedWarning(warn)})
		if len(notices) != 1 || notices[0].Code != "aux-file-skipped" {
			t.Fatalf("%s: notices = %+v, want one aux-file-skipped", tc.host, notices)
		}
		msg := notices[0].Message
		if !strings.Contains(msg, tc.host) || !strings.Contains(msg, tc.reason) {
			t.Errorf("message %q lacks host path or reason %q", msg, tc.reason)
		}
		if strings.Contains(msg, outside) || strings.Contains(msg, "secret-content") || strings.Contains(msg, auxSkippedPrefix) {
			t.Errorf("message %q leaks resolved target, content, or prefix", msg)
		}
	}
}

func TestAuxSkipClassifiedBeforeEmbeddedPatterns(t *testing.T) {
	noticeEnv(t)
	// A host path may contain text that other cases match on.
	w := auxSkippedWarning("cannot read /h/statusLine/unsupported/aux protocol/x: read host input /h/statusLine/unsupported/aux protocol/x: is not a regular file")
	notices := sessionNotices([]string{w})
	if len(notices) != 1 || notices[0].Code != "aux-file-skipped" {
		t.Fatalf("notices = %+v", notices)
	}
}

func TestUnclassifiedWarningBecomesGenericNotice(t *testing.T) {
	noticeEnv(t)
	w := "something new went sideways"
	notices := sessionNotices([]string{w})
	if len(notices) != 1 || notices[0].Code != "config-warning" || notices[0].Message != w {
		t.Fatalf("notices = %+v", notices)
	}
}
