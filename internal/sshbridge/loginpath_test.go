package sshbridge

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeShell writes an executable standing in for $SHELL: it runs body,
// then the -c script with sh.
func fakeShell(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fakesh")
	script := "#!/bin/sh\n[ \"$1\" = -lc ] || exit 9\n" + body + "\nexec /bin/sh -c \"$2\"\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoginPATH(t *testing.T) {
	sh := fakeShell(t, "echo 'welcome to gpu2'\nPATH=/home/u/.local/bin:/usr/bin; export PATH")
	if got := LoginPATH(sh); got != "/home/u/.local/bin:/usr/bin" {
		t.Fatalf("LoginPATH = %q", got)
	}
	if got := LoginPATH(""); got != "" {
		t.Fatalf("empty shell: %q", got)
	}
	if got := LoginPATH("fakesh"); got != "" {
		t.Fatalf("relative shell: %q", got)
	}
	if got := LoginPATH(fakeShell(t, "exit 1")); got != "" {
		t.Fatalf("failing shell: %q", got)
	}
}

func TestLoginPATHTimeout(t *testing.T) {
	orig := loginPathTimeout
	t.Cleanup(func() { loginPathTimeout = orig })
	loginPathTimeout = 200 * time.Millisecond
	// A background child keeps stdout open: the whole group must go.
	sh := fakeShell(t, "sleep 30 &\nsleep 30")
	start := time.Now()
	if got := LoginPATH(sh); got != "" {
		t.Fatalf("LoginPATH = %q", got)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestMergePATH(t *testing.T) {
	cases := []struct{ login, current, want string }{
		{"/home/u/.local/bin:/usr/bin", "/usr/local/bin:/usr/bin:/bin", "/home/u/.local/bin:/usr/bin:/usr/local/bin:/bin"},
		{"", "/usr/bin:/bin", "/usr/bin:/bin"},
		{"/a::.:bin:/a", "/b", "/a:/b"},
	}
	for _, c := range cases {
		if got := MergePATH(c.login, c.current); got != c.want {
			t.Errorf("MergePATH(%q, %q) = %q, want %q", c.login, c.current, got, c.want)
		}
	}
}
