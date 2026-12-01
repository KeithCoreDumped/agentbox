package oauthbridge

import (
	"encoding/base64"
	"errors"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
	"github.com/KeithCoreDumped/agentbox/internal/testutil"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func saveHooks(t *testing.T) {
	t.Helper()
	origOS := currentOS
	origSec := runSecurity
	origST := runSecretTool
	origLP := lookPath
	origHome := userHomeDir
	origOwned := ownedByUser
	t.Cleanup(func() {
		currentOS = origOS
		runSecurity = origSec
		runSecretTool = origST
		lookPath = origLP
		userHomeDir = origHome
		ownedByUser = origOwned
	})
}

func writeTempCredFile(t *testing.T, dir, name string, content []byte, mode fs.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, content, mode); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatalf("chmod temp file: %v", err)
	}
	return p
}

func TestReadDarwinKeychainAndBase64Decoding(t *testing.T) {
	saveHooks(t)
	currentOS = "darwin"

	payload := `{"auth_method":"consumer","token":{"access_token":"tok-abc","refresh_token":"ref-xyz"}}`
	encoded := "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(payload)) + "\n"

	var gotArgs []string
	runSecurity = func(args ...string) ([]byte, string, int, error) {
		gotArgs = append([]string(nil), args...)
		return []byte(encoded), "", 0, nil
	}

	res, err := Read(Spec{
		Service:       "gemini",
		Account:       "antigravity",
		KeyringPrefix: "go-keyring-base64:",
	})
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	wantArgs := []string{"find-generic-password", "-s", "gemini", "-a", "antigravity", "-w"}
	if !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("security args = %v, want %v", gotArgs, wantArgs)
	}
	if res.Source != SourceKeychain {
		t.Errorf("Source = %q, want %q", res.Source, SourceKeychain)
	}
	if string(res.Raw) != payload {
		t.Errorf("Raw = %q, want %q", string(res.Raw), payload)
	}
	if strings.Contains(res.Location, "tok-abc") || strings.Contains(res.Location, "ref-xyz") {
		t.Errorf("Location leaked secret: %q", res.Location)
	}
	if !strings.Contains(res.Location, SourceKeychain) || !strings.Contains(res.Location, "gemini") || !strings.Contains(res.Location, "antigravity") {
		t.Errorf("Location missing source/entry: %q", res.Location)
	}
}

func TestReadDarwinInvalidBase64RedactsSecret(t *testing.T) {
	saveHooks(t)
	currentOS = "darwin"

	secretSubstr := "SUPER_SECRET_TOKEN_VALUE_12345"
	runSecurity = func(args ...string) ([]byte, string, int, error) {
		return []byte("go-keyring-base64:!!!" + secretSubstr + "!!!\n"), "", 0, nil
	}

	_, err := Read(Spec{
		Service:       "gemini",
		Account:       "antigravity",
		KeyringPrefix: "go-keyring-base64:",
	})
	if err == nil {
		t.Fatal("expected decode error, got nil")
	}
	if strings.Contains(err.Error(), secretSubstr) {
		t.Fatalf("error leaked secret substring: %v", err)
	}
	if !strings.Contains(err.Error(), "gemini") || !strings.Contains(err.Error(), "antigravity") {
		t.Errorf("error should name keyring entry: %v", err)
	}
}

func TestReadLinuxSecretService(t *testing.T) {
	saveHooks(t)
	currentOS = "linux"

	payload := `{"auth_method":"consumer","token":{"access_token":"linux-tok"}}`
	encoded := "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(payload))

	lookPath = func(file string) (string, error) {
		if file != "secret-tool" {
			t.Fatalf("unexpected lookPath(%q)", file)
		}
		return "/usr/bin/secret-tool", nil
	}
	var gotArgs []string
	runSecretTool = func(args ...string) ([]byte, string, int, error) {
		gotArgs = append([]string(nil), args...)
		return []byte(encoded + "\r\n"), "", 0, nil
	}

	res, err := Read(Spec{
		Service:       "gemini",
		Account:       "antigravity",
		KeyringPrefix: "go-keyring-base64:",
	})
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	wantArgs := []string{"lookup", "service", "gemini", "username", "antigravity"}
	if !slices.Equal(gotArgs, wantArgs) {
		t.Fatalf("secret-tool args = %v, want %v", gotArgs, wantArgs)
	}
	if res.Source != SourceSecretService {
		t.Errorf("Source = %q, want %q", res.Source, SourceSecretService)
	}
	if string(res.Raw) != payload {
		t.Errorf("Raw = %q, want %q", string(res.Raw), payload)
	}
}

func TestReadSourcePriorityAndFallbacks(t *testing.T) {
	dir := testutil.CanonicalTempDir(t)
	filePath := writeTempCredFile(t, dir, "token.json", []byte(`{"from":"file"}`), 0o600)

	t.Run("keyring preferred over file", func(t *testing.T) {
		saveHooks(t)
		currentOS = "darwin"
		runSecurity = func(args ...string) ([]byte, string, int, error) {
			return []byte(`{"from":"keychain"}` + "\n"), "", 0, nil
		}
		res, err := Read(Spec{
			Service:  "gemini",
			Account:  "antigravity",
			FilePath: filePath,
		})
		if err != nil {
			t.Fatalf("Read failed: %v", err)
		}
		if res.Source != SourceKeychain || string(res.Raw) != `{"from":"keychain"}` {
			t.Fatalf("got source=%q raw=%q, want keychain", res.Source, string(res.Raw))
		}
	})

	t.Run("darwin keychain not found falls back to file", func(t *testing.T) {
		saveHooks(t)
		currentOS = "darwin"
		runSecurity = func(args ...string) ([]byte, string, int, error) {
			return nil, "The specified item could not be found in the keychain.", 44, errors.New("exit status 44")
		}
		res, err := Read(Spec{
			Service:  "gemini",
			Account:  "antigravity",
			FilePath: filePath,
		})
		if err != nil {
			t.Fatalf("Read failed: %v", err)
		}
		if res.Source != SourceFile || string(res.Raw) != `{"from":"file"}` {
			t.Fatalf("got source=%q raw=%q, want file", res.Source, string(res.Raw))
		}
	})

	t.Run("linux missing secret-tool falls back to file", func(t *testing.T) {
		saveHooks(t)
		currentOS = "linux"
		lookPath = func(string) (string, error) {
			return "", errors.New("not found in PATH")
		}
		res, err := Read(Spec{
			Service:  "gemini",
			Account:  "antigravity",
			FilePath: filePath,
		})
		if err != nil {
			t.Fatalf("Read failed: %v", err)
		}
		if res.Source != SourceFile || string(res.Raw) != `{"from":"file"}` {
			t.Fatalf("got source=%q raw=%q, want file", res.Source, string(res.Raw))
		}
	})

	t.Run("linux secret-tool error and missing file reports both", func(t *testing.T) {
		saveHooks(t)
		currentOS = "linux"
		lookPath = func(string) (string, error) {
			return "", errors.New("not found")
		}
		missing := filepath.Join(dir, "does-not-exist")
		_, err := Read(Spec{
			Service:  "gemini",
			Account:  "antigravity",
			FilePath: missing,
		})
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !strings.Contains(err.Error(), "secret-tool") || !strings.Contains(err.Error(), missing) {
			t.Errorf("error should mention both keyring failure and missing file: %v", err)
		}
	})

	t.Run("both not found wraps ErrNotFound", func(t *testing.T) {
		saveHooks(t)
		currentOS = "linux"
		lookPath = func(string) (string, error) { return "/usr/bin/secret-tool", nil }
		runSecretTool = func(args ...string) ([]byte, string, int, error) {
			return nil, "", 1, errors.New("exit status 1")
		}
		missing := filepath.Join(dir, "does-not-exist")
		_, err := Read(Spec{
			Service:  "gemini",
			Account:  "antigravity",
			FilePath: missing,
		})
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got: %v", err)
		}
	})

	t.Run("tilde expansion works", func(t *testing.T) {
		saveHooks(t)
		currentOS = "darwin"
		userHomeDir = func() (string, error) { return dir, nil }
		runSecurity = func(args ...string) ([]byte, string, int, error) {
			return nil, "could not be found", 44, errors.New("exit 44")
		}
		res, err := Read(Spec{
			Service:  "gemini",
			Account:  "antigravity",
			FilePath: "~/token.json",
		})
		if err != nil {
			t.Fatalf("Read failed: %v", err)
		}
		if res.Source != SourceFile || string(res.Raw) != `{"from":"file"}` {
			t.Fatalf("got source=%q raw=%q, want file", res.Source, string(res.Raw))
		}
	})
}

func TestReadFileValidation(t *testing.T) {
	dir := testutil.CanonicalTempDir(t)

	t.Run("symlink rejected", func(t *testing.T) {
		target := writeTempCredFile(t, dir, "real.json", []byte(`{"ok":true}`), 0o600)
		link := filepath.Join(dir, "link.json")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		_, err := Read(Spec{FilePath: link})
		if err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error, got: %v", err)
		}
	})

	t.Run("directory rejected", func(t *testing.T) {
		sub := filepath.Join(dir, "subdir")
		if err := os.Mkdir(sub, 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		_, err := Read(Spec{FilePath: sub})
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected non-regular file error, got: %v", err)
		}
	})

	t.Run("not owned by current user rejected", func(t *testing.T) {
		saveHooks(t)
		ownedByUser = func(fs.FileInfo) bool { return false }
		p := writeTempCredFile(t, dir, "other-owner.json", []byte(`{"ok":true}`), 0o600)
		_, err := Read(Spec{FilePath: p})
		if err == nil || !strings.Contains(err.Error(), "not owned") {
			t.Fatalf("expected ownership error, got: %v", err)
		}
	})

	t.Run("oversize rejected", func(t *testing.T) {
		p := writeTempCredFile(t, dir, "big.json", make([]byte, 128), 0o600)
		_, err := Read(Spec{FilePath: p, MaxSize: 64})
		if err == nil || !strings.Contains(err.Error(), "larger than 64") {
			t.Fatalf("expected oversize error, got: %v", err)
		}
	})

	t.Run("mode 0644 warns but succeeds", func(t *testing.T) {
		p := writeTempCredFile(t, dir, "loose.json", []byte(`{"ok":true}`), 0o644)
		res, err := Read(Spec{FilePath: p})
		if err != nil {
			t.Fatalf("Read failed: %v", err)
		}
		if string(res.Raw) != `{"ok":true}` {
			t.Errorf("Raw = %q, want %q", string(res.Raw), `{"ok":true}`)
		}
		if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "chmod 600") {
			t.Fatalf("expected chmod 600 warning, got: %v", res.Warnings)
		}
	})
}

func TestProbeDoesNotReadSecrets(t *testing.T) {
	dir := testutil.CanonicalTempDir(t)
	filePath := writeTempCredFile(t, dir, "cred.json", []byte(`{"secret":"never-read"}`), 0o644)

	t.Run("darwin probe omits -w and detects presence", func(t *testing.T) {
		saveHooks(t)
		currentOS = "darwin"
		var gotArgs []string
		runSecurity = func(args ...string) ([]byte, string, int, error) {
			gotArgs = append([]string(nil), args...)
			return []byte("keychain: \"login.keychain-db\"\n"), "", 0, nil
		}
		pr := Probe(Spec{
			Service:  "gemini",
			Account:  "antigravity",
			FilePath: filePath,
		})
		if slices.Contains(gotArgs, "-w") {
			t.Fatalf("Probe must not pass -w to security: %v", gotArgs)
		}
		wantArgs := []string{"find-generic-password", "-s", "gemini", "-a", "antigravity"}
		if !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("security args = %v, want %v", gotArgs, wantArgs)
		}
		if !pr.Found || pr.Source != SourceKeychain {
			t.Fatalf("Probe = %+v, want Found=true Source=%q", pr, SourceKeychain)
		}
	})

	t.Run("darwin probe falls back to file stat and reports perm warning", func(t *testing.T) {
		saveHooks(t)
		currentOS = "darwin"
		runSecurity = func(args ...string) ([]byte, string, int, error) {
			return nil, "could not be found", 44, errors.New("exit 44")
		}
		pr := Probe(Spec{
			Service:  "gemini",
			Account:  "antigravity",
			FilePath: filePath,
		})
		if !pr.Found || pr.Source != SourceFile {
			t.Fatalf("Probe = %+v, want Found=true Source=%q", pr, SourceFile)
		}
		if pr.KeyringError != "" || pr.FileError != "" {
			t.Errorf("unexpected errors: %+v", pr)
		}
		if len(pr.Warnings) != 1 || !strings.Contains(pr.Warnings[0], "chmod 600") {
			t.Errorf("expected chmod 600 warning, got: %v", pr.Warnings)
		}
	})

	t.Run("linux probe uses search not lookup", func(t *testing.T) {
		saveHooks(t)
		currentOS = "linux"
		lookPath = func(string) (string, error) { return "/usr/bin/secret-tool", nil }
		var gotArgs []string
		runSecretTool = func(args ...string) ([]byte, string, int, error) {
			gotArgs = append([]string(nil), args...)
			return []byte("[/org/freedesktop/secrets/collection/login/1]\nattribute.service = gemini\n"), "", 0, nil
		}
		pr := Probe(Spec{
			Service: "gemini",
			Account: "antigravity",
		})
		wantArgs := []string{"search", "service", "gemini", "username", "antigravity"}
		if !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("secret-tool args = %v, want %v", gotArgs, wantArgs)
		}
		if !pr.Found || pr.Source != SourceSecretService {
			t.Fatalf("Probe = %+v, want Found=true Source=%q", pr, SourceSecretService)
		}
	})

	t.Run("probe reports absence cleanly", func(t *testing.T) {
		saveHooks(t)
		currentOS = "darwin"
		runSecurity = func(args ...string) ([]byte, string, int, error) {
			return nil, "could not be found", 44, errors.New("exit 44")
		}
		pr := Probe(Spec{
			Service:  "gemini",
			Account:  "antigravity",
			FilePath: filepath.Join(dir, "missing.json"),
		})
		if pr.Found || pr.KeyringError != "" || pr.FileError != "" {
			t.Fatalf("Probe = %+v, want clean not-found", pr)
		}
	})
}

func TestWriteExecFile(t *testing.T) {
	runDir := testutil.CanonicalTempDir(t)
	data := []byte(`{"token":"secret"}`)
	rw, err := rundir.Open(runDir)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()

	rel, fileName, err := WriteExecFile(rw, "exec-123", "agy-oauth.json", data)
	if err != nil {
		t.Fatalf("WriteExecFile failed: %v", err)
	}
	hostPath := filepath.Join(runDir, rel)
	if fileName != "exec-123.agy-oauth.json" {
		t.Errorf("fileName = %q, want %q", fileName, "exec-123.agy-oauth.json")
	}
	wantPath := filepath.Join(runDir, "exec", "exec-123.agy-oauth.json")
	if hostPath != wantPath {
		t.Errorf("hostPath = %q, want %q", hostPath, wantPath)
	}

	fi, err := os.Stat(hostPath)
	if err != nil {
		t.Fatalf("stat staged file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %04o, want 0600", fi.Mode().Perm())
	}
	got, err := os.ReadFile(hostPath)
	if err != nil {
		t.Fatalf("read staged file: %v", err)
	}
	if string(got) != string(data) {
		t.Errorf("content = %q, want %q", string(got), string(data))
	}

	for _, tc := range []struct {
		execID string
		name   string
	}{
		{"", "a"},
		{"a", ""},
		{"../bad", "a"},
		{"a", "../bad"},
		{"a/b", "c"},
		{"a", "b/c"},
	} {
		if _, _, err := WriteExecFile(rw, tc.execID, tc.name, data); err == nil {
			t.Errorf("WriteExecFile(%q, %q) expected error, got nil", tc.execID, tc.name)
		}
	}
}

// A container that replaced exec/ with a link to a host directory must not
// get the credential written there: the link is replaced by a real
// directory inside the run directory.
func TestWriteExecFileDoesNotFollowPlantedExecLink(t *testing.T) {
	runDir, outside := testutil.CanonicalTempDir(t), testutil.CanonicalTempDir(t)
	if err := os.Symlink(outside, filepath.Join(runDir, "exec")); err != nil {
		t.Fatal(err)
	}
	rw, err := rundir.Open(runDir)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	rel, _, err := WriteExecFile(rw, "e1", "agy-oauth-token", []byte("secret"))
	if err != nil {
		t.Fatalf("WriteExecFile: %v", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("credential written outside the run directory: %v", entries)
	}
	if fi, err := os.Lstat(filepath.Join(runDir, "exec")); err != nil || !fi.IsDir() {
		t.Fatalf("exec not repaired into a directory: %v, %v", fi, err)
	}
	if b, err := os.ReadFile(filepath.Join(runDir, rel)); err != nil || string(b) != "secret" {
		t.Fatalf("staged = %q, %v", b, err)
	}
}
