package sshbridge

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAskpassAnswers(t *testing.T) {
	// Prompt texts as recorded in docs/validation/261221-remote-ssh-auth.md §3(c).
	answer := []string{
		"alice@127.0.0.1's password: ",
		"(alice@127.0.0.1) Password: ",
		"ALICE@db.example.com'S PASSWORD:",
		"bob@[::1]'s password:\n",
		"(alice@cistn02) password:\t ",
	}
	decline := []string{
		"(carol@127.0.0.1) Verification code: ",
		"Enter passphrase for key 'keys/id_pp': ",
		"The authenticity of host '[127.0.0.1]:59734 ([127.0.0.1]:59734)' can't be established.\nED25519 key fingerprint is: SHA256:x\nThis key is not known by any other names.\nAre you sure you want to continue connecting (yes/no/[fingerprint])? ",
		"Password: ",
		"alice@127.0.0.1's password: extra",
		"alice@127.0.0.1's  password: ",
		"x alice@127.0.0.1's password: ",
		"(alice@127.0.0.1) Password for alice: ",
		"You are required to change your password immediately (administrator enforced)",
		"New password: ",
		"",
	}
	for _, p := range answer {
		if !AskpassAnswers(p, "") {
			t.Errorf("AskpassAnswers(%q) = false, want true", p)
		}
	}
	for _, p := range decline {
		if AskpassAnswers(p, "") {
			t.Errorf("AskpassAnswers(%q) = true, want false", p)
		}
	}
	for _, kind := range []string{"confirm", "none", "secret"} {
		if AskpassAnswers("alice@127.0.0.1's password: ", kind) {
			t.Errorf("answered with SSH_ASKPASS_PROMPT=%s", kind)
		}
	}
}

func TestAskpassServerAnswersOnce(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "ap")
	srv, err := startAskpassServer(sock, "s3cr et'\"$x")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if st, err := os.Stat(sock); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("askpass socket mode: %v %v", st, err)
	}
	srv.setPID(4242)
	if _, err := askpassFetch(sock, 999); err == nil {
		t.Fatal("answered a process that is not the registered ssh")
	}
	pw, err := askpassFetch(sock, 4242)
	if err != nil || pw != "s3cr et'\"$x" {
		t.Fatalf("first fetch = %q, %v", pw, err)
	}
	if _, err := askpassFetch(sock, 4242); err == nil || !strings.Contains(err.Error(), "once") {
		t.Fatalf("second fetch for the same ssh: %v, want refusal", err)
	}
	if req, ans := srv.stats(); req != 3 || ans != 1 {
		t.Fatalf("stats = %d requests, %d answered; want 3, 1", req, ans)
	}
	srv.Close()
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatalf("socket left after Close: %v", err)
	}
}

func TestRunAskpass(t *testing.T) {
	sock := filepath.Join(shortTempDir(t), "ap")
	srv, err := startAskpassServer(sock, "Zq9xSecret")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.setPID(os.Getppid()) // RunAskpass identifies its ssh by its parent
	t.Setenv(askpassSocketEnv, sock)
	t.Setenv("SSH_ASKPASS_PROMPT", "")

	run := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		rc := RunAskpass(args, &out, &errb)
		if strings.Contains(errb.String(), "Zq9xSecret") {
			t.Errorf("stderr may contain the password: %q", errb.String())
		}
		return rc, out.String()
	}
	if rc, out := run("(carol@h) Verification code: "); rc == 0 || out != "" {
		t.Fatalf("TOTP prompt answered: %d %q", rc, out)
	}
	if rc, out := run("a", "b"); rc == 0 || out != "" {
		t.Fatalf("two arguments answered: %d %q", rc, out)
	}
	t.Setenv("SSH_ASKPASS_PROMPT", "confirm")
	if rc, _ := run("alice@h's password: "); rc == 0 {
		t.Fatal("confirm prompt answered")
	}
	t.Setenv("SSH_ASKPASS_PROMPT", "")
	if rc, out := run("alice@h's password: "); rc != 0 || out != "Zq9xSecret\n" {
		t.Fatalf("password prompt: %d %q", rc, out)
	}
	if rc, out := run("(alice@h) Password: "); rc == 0 || out != "" {
		t.Fatalf("second prompt of the same ssh answered: %d %q", rc, out)
	}
	t.Setenv(askpassSocketEnv, "")
	if rc, _ := run("alice@h's password: "); rc == 0 {
		t.Fatal("answered without a socket")
	}
}

// shortTempDir is a temporary directory with a path short enough for a
// unix socket (t.TempDir on macOS is under a long $TMPDIR).
func shortTempDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "abx-t")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}
