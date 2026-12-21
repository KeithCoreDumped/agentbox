package sshbridge

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Auth is how an agentbox-managed master authenticates. Password and
// Identity are mutually exclusive; with neither, ssh uses the user's
// ssh_config, keys and agent in BatchMode.
type Auth struct {
	// Password is answered once through __ssh-askpass.
	Password string
	// Identity is a private key path (absolute or "~/..."), used with
	// IdentitiesOnly=yes in BatchMode.
	Identity string
}

// Validate checks the combination and values.
func (a Auth) Validate() error {
	if a.Password != "" && a.Identity != "" {
		return errors.New("password and identity are mutually exclusive")
	}
	if strings.ContainsAny(a.Password, "\r\n\x00") {
		return errors.New("password must not contain line breaks or NUL")
	}
	if a.Identity != "" {
		if strings.ContainsFunc(a.Identity, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return errors.New("identity path contains control characters")
		}
		if p := ExpandHome(a.Identity); !filepath.IsAbs(p) {
			return fmt.Errorf("identity %q must be an absolute path or start with ~/", a.Identity)
		}
	}
	return nil
}

// Method names the authentication method: password, identity or default.
func (a Auth) Method() string {
	switch {
	case a.Password != "":
		return "password"
	case a.Identity != "":
		return "identity"
	}
	return "default"
}

// Key is the stable 16-hex-digit name of the master for (d, a): an HMAC
// over the normalized destination (host lowercased, as ssh does), the
// method and the password or identity path. The HMAC key is a random
// per-user secret in the state directory, so the name, which appears in
// socket paths and may appear in logs, allows no offline guessing of a
// weak password.
func (a Auth) Key(d Dest) string {
	m := hmac.New(sha256.New, keySecret())
	secret := a.Password
	if a.Identity != "" {
		secret = filepath.Clean(ExpandHome(a.Identity))
	}
	for _, s := range []string{"agentbox-cm-v1", d.User, strings.ToLower(d.Host), d.Port, a.Method(), secret} {
		m.Write([]byte(s))
		m.Write([]byte{0})
	}
	return hex.EncodeToString(m.Sum(nil)[:8])
}

var (
	secretMu    sync.Mutex
	secretCache = map[string][]byte{}
)

// keySecretFile holds the HMAC key of Auth.Key.
func keySecretFile() string { return filepath.Join(sshStateDir(), "master-key") }

// keySecret loads or creates the per-user HMAC key. When the state
// directory is unusable the key is per process: masters are then not
// shared between processes, but no secret leaks.
func keySecret() []byte {
	secretMu.Lock()
	defer secretMu.Unlock()
	path := keySecretFile()
	if k, ok := secretCache[path]; ok {
		return k
	}
	k, err := loadOrCreateSecret(path)
	if err != nil {
		k = make([]byte, 32)
		_, _ = rand.Read(k)
	}
	secretCache[path] = k
	return k
}

func loadOrCreateSecret(path string) ([]byte, error) {
	for range 3 {
		if k, err := os.ReadFile(path); err == nil && len(k) == 32 {
			return k, nil
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		k := make([]byte, 32)
		if _, err := rand.Read(k); err != nil {
			return nil, err
		}
		tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
		if err := os.WriteFile(tmp, k, 0o600); err != nil {
			return nil, err
		}
		// Link fails if another process created the file first; the
		// next round reads theirs.
		err := os.Link(tmp, path)
		os.Remove(tmp)
		if err == nil {
			return k, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	return nil, errors.New("cannot create " + path)
}

// ExpandHome expands a leading "~/" to the user's home directory.
func ExpandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, rest)
		}
	}
	return p
}

// sshKeygenBin names ssh-keygen; tests may point it elsewhere.
var sshKeygenBin = "ssh-keygen"

// CheckIdentity reports why the private key at path cannot be used by a
// BatchMode master: missing, not a regular file, readable by others (ssh
// refuses such keys), protected by a passphrase (BatchMode then only
// says "Permission denied"), or not a private key at all.
func CheckIdentity(ctx context.Context, path string) error {
	p := ExpandHome(path)
	st, err := os.Stat(p)
	if err != nil {
		return fmt.Errorf("identity %s: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("identity %s is not a regular file", path)
	}
	if perm := st.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("identity %s has permissions %04o; ssh ignores private keys accessible by others (chmod 600 %s)", path, perm, path)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sshKeygenBin, "-y", "-P", "", "-f", p)
	var errb bytes.Buffer
	cmd.Stderr = &errb // stdin /dev/null, stdout discarded
	err = cmd.Run()
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(errb.String())
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return fmt.Errorf("identity %s: cannot run ssh-keygen: %w", path, err)
	}
	if strings.Contains(msg, "incorrect passphrase") || strings.Contains(msg, "passphrase") {
		return fmt.Errorf("identity %s is protected by a passphrase; agentbox connects in BatchMode and cannot unlock it (use a key without a passphrase)", path)
	}
	return fmt.Errorf("identity %s is not a usable private key: %s", path, SanitizeLine(msg, 200))
}
