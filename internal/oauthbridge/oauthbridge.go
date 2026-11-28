// Package oauthbridge provides reusable host OAuth credential reading,
// validation, redaction, probing, and per-session staging. It does not
// interpret CLI-specific credential payloads; callers supply a Spec and
// validate the returned raw bytes themselves.
package oauthbridge

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
)

const (
	// SourceKeychain identifies a credential read from the macOS Keychain.
	SourceKeychain = "oauth-keychain"
	// SourceSecretService identifies a credential read from Linux Secret Service.
	SourceSecretService = "oauth-secret-service"
	// SourceFile identifies a credential read from a host file.
	SourceFile = "oauth-file"

	// DefaultMaxSize bounds credential payloads when Spec.MaxSize is unset.
	DefaultMaxSize = 64 << 10
)

// ErrNotFound reports that no credential exists in the checked source(s).
var ErrNotFound = errors.New("oauth credential not found")

// Spec describes where to locate and how to decode a host OAuth credential.
type Spec struct {
	Service       string
	Account       string
	FilePath      string
	KeyringPrefix string
	MaxSize       int64
}

// Result holds an in-memory host credential and its redacted provenance.
// Raw is never cached to host disk by this package.
type Result struct {
	Source   string
	Location string
	Raw      []byte
	Warnings []string
}

// ProbeResult reports credential presence without reading secret values.
type ProbeResult struct {
	Found        bool
	Source       string
	Location     string
	KeyringError string
	FileError    string
	Warnings     []string
}

// Package-level hooks overridden in unit tests.
var (
	currentOS     = runtime.GOOS
	runSecurity   = defaultRunSecurity
	runSecretTool = defaultRunSecretTool
	lookPath      = exec.LookPath
	userHomeDir   = os.UserHomeDir
	ownedByUser   = platform.OwnedByCurrentUser
)

func defaultRunSecurity(args ...string) ([]byte, string, int, error) {
	return runCommand("/usr/bin/security", args...)
}

func defaultRunSecretTool(args ...string) ([]byte, string, int, error) {
	return runCommand("secret-tool", args...)
}

func runCommand(name string, args ...string) ([]byte, string, int, error) {
	cmd := exec.Command(name, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return outBuf.Bytes(), errBuf.String(), 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return outBuf.Bytes(), errBuf.String(), exitErr.ExitCode(), err
	}
	return outBuf.Bytes(), errBuf.String(), -1, err
}

func (s Spec) maxSize() int64 {
	if s.MaxSize > 0 {
		return s.MaxSize
	}
	return DefaultMaxSize
}

func expandPath(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") || (filepath.Separator != '/' && strings.HasPrefix(p, "~"+string(filepath.Separator))) {
		home, err := userHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot resolve home directory: %v", err)
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

// Read retrieves the host OAuth credential described by spec. It tries the OS
// keyring first (when Service and Account are set) and falls back to FilePath
// when the keyring entry is absent or the keyring backend is unavailable.
// Returned errors never include credential values.
func Read(spec Spec) (Result, error) {
	maxSize := spec.maxSize()

	var keyringErr error
	var keyringNotFound bool
	if spec.Service != "" && spec.Account != "" {
		res, corrupt, err := readKeyring(spec, maxSize)
		if err == nil {
			return res, nil
		}
		if corrupt {
			return Result{}, err
		}
		if errors.Is(err, ErrNotFound) {
			keyringNotFound = true
		} else {
			keyringErr = err
		}
	}

	if spec.FilePath != "" {
		res, err := readFile(spec.FilePath, maxSize)
		if err == nil {
			return res, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return Result{}, err
		}
		if keyringErr != nil {
			return Result{}, fmt.Errorf("%v; fallback %v", keyringErr, err)
		}
		if keyringNotFound {
			return Result{}, fmt.Errorf("%s and %v: %w", keyringLocation(spec), err, ErrNotFound)
		}
		return Result{}, err
	}

	if keyringErr != nil {
		return Result{}, keyringErr
	}
	if keyringNotFound {
		return Result{}, fmt.Errorf("%s: %w", keyringLocation(spec), ErrNotFound)
	}
	return Result{}, fmt.Errorf("no oauth credential source configured: %w", ErrNotFound)
}

func keyringLocation(spec Spec) string {
	switch currentOS {
	case "darwin":
		return fmt.Sprintf("%s (%s/%s)", SourceKeychain, spec.Service, spec.Account)
	case "linux":
		return fmt.Sprintf("%s (%s/%s)", SourceSecretService, spec.Service, spec.Account)
	default:
		return fmt.Sprintf("oauth-keyring (%s/%s)", spec.Service, spec.Account)
	}
}

// readKeyring reads and decodes the credential from the platform keyring.
// corrupt is true when an entry was found but failed size or decoding checks.
func readKeyring(spec Spec, maxSize int64) (res Result, corrupt bool, err error) {
	loc := keyringLocation(spec)
	var src string
	var raw []byte

	switch currentOS {
	case "darwin":
		src = SourceKeychain
		stdout, stderr, exitCode, runErr := runSecurity("find-generic-password", "-s", spec.Service, "-a", spec.Account, "-w")
		if runErr != nil {
			if exitCode == 44 || strings.Contains(strings.ToLower(stderr), "could not be found") {
				return Result{}, false, fmt.Errorf("%s: %w", loc, ErrNotFound)
			}
			if errors.Is(runErr, fs.ErrNotExist) {
				return Result{}, false, fmt.Errorf("%s: /usr/bin/security not found", loc)
			}
			if exitCode > 0 {
				return Result{}, false, fmt.Errorf("%s: keychain read failed (exit %d)", loc, exitCode)
			}
			return Result{}, false, fmt.Errorf("%s: keychain backend unavailable", loc)
		}
		raw = stdout

	case "linux":
		src = SourceSecretService
		if _, lpErr := lookPath("secret-tool"); lpErr != nil {
			return Result{}, false, fmt.Errorf("%s: secret-tool not found; install libsecret-tools or use file-based token storage", loc)
		}
		stdout, stderr, exitCode, runErr := runSecretTool("lookup", "service", spec.Service, "username", spec.Account)
		if runErr != nil {
			if exitCode == 1 && len(bytes.TrimSpace(stdout)) == 0 && strings.TrimSpace(stderr) == "" {
				return Result{}, false, fmt.Errorf("%s: %w", loc, ErrNotFound)
			}
			if exitCode > 0 {
				return Result{}, false, fmt.Errorf("%s: secret-tool failed (exit %d); ensure a D-Bus session bus and Secret Service daemon are running (install libsecret-tools) or use file-based token storage", loc, exitCode)
			}
			return Result{}, false, fmt.Errorf("%s: secret-tool backend unavailable; install libsecret-tools or use file-based token storage", loc)
		}
		raw = stdout

	default:
		return Result{}, false, fmt.Errorf("%s: keyring backend unsupported on %s", loc, currentOS)
	}

	decoded, decErr := decodeKeyringValue(raw, spec.KeyringPrefix, maxSize, loc)
	if decErr != nil {
		return Result{}, true, decErr
	}
	return Result{
		Source:   src,
		Location: loc,
		Raw:      decoded,
	}, false, nil
}

func decodeKeyringValue(raw []byte, prefix string, maxSize int64, location string) ([]byte, error) {
	trimmed := bytes.TrimRight(raw, "\r\n")
	if int64(len(trimmed)) > maxSize {
		return nil, fmt.Errorf("%s: credential exceeds maximum size of %d bytes", location, maxSize)
	}
	if prefix != "" && bytes.HasPrefix(trimmed, []byte(prefix)) {
		encoded := trimmed[len(prefix):]
		decoded, err := base64.StdEncoding.DecodeString(string(encoded))
		if err != nil {
			return nil, fmt.Errorf("%s: failed to decode %s keyring payload", location, prefix)
		}
		if int64(len(decoded)) > maxSize {
			return nil, fmt.Errorf("%s: credential exceeds maximum size of %d bytes", location, maxSize)
		}
		return decoded, nil
	}
	out := make([]byte, len(trimmed))
	copy(out, trimmed)
	return out, nil
}

func readFile(rawPath string, maxSize int64) (Result, error) {
	path, err := expandPath(rawPath)
	if err != nil {
		return Result{}, fmt.Errorf("%s: %v", SourceFile, err)
	}
	loc := fmt.Sprintf("%s (%s)", SourceFile, path)

	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Result{}, fmt.Errorf("%s: %w", loc, ErrNotFound)
	}
	if err != nil {
		return Result{}, fmt.Errorf("%s: cannot stat file: %v", loc, err)
	}
	if err := validateFileInfo(fi, path, maxSize); err != nil {
		return Result{}, fmt.Errorf("%s: %v", loc, err)
	}

	var warnings []string
	if fi.Mode().Perm()&0o077 != 0 {
		warnings = append(warnings, fmt.Sprintf("%s has mode %04o; restrict it with `chmod 600`", path, fi.Mode().Perm()))
	}

	// O_NOFOLLOW is not portable through os; re-check identity after open
	// so a swap between Lstat and Open is detected.
	f, err := os.Open(path)
	if err != nil {
		return Result{}, fmt.Errorf("%s: cannot open file: %v", loc, err)
	}
	defer f.Close()

	ofi, err := f.Stat()
	if err != nil || !os.SameFile(fi, ofi) {
		return Result{}, fmt.Errorf("%s: file changed while being read", loc)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return Result{}, fmt.Errorf("%s: cannot read file", loc)
	}
	if int64(len(data)) > maxSize {
		return Result{}, fmt.Errorf("%s: file is larger than %d bytes", loc, maxSize)
	}

	return Result{
		Source:   SourceFile,
		Location: loc,
		Raw:      data,
		Warnings: warnings,
	}, nil
}

func validateFileInfo(fi fs.FileInfo, path string, maxSize int64) error {
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s is a symlink; refusing to read credentials through it", path)
	case !fi.Mode().IsRegular():
		return fmt.Errorf("%s is not a regular file", path)
	case !ownedByUser(fi):
		return fmt.Errorf("%s is not owned by the current user", path)
	case fi.Size() > maxSize:
		return fmt.Errorf("%s is larger than %d bytes", path, maxSize)
	}
	return nil
}

// Probe checks whether a credential described by spec is present without
// reading any secret values. Intended for diagnostic commands such as doctor.
func Probe(spec Spec) ProbeResult {
	maxSize := spec.maxSize()
	var res ProbeResult

	if spec.Service != "" && spec.Account != "" {
		loc := keyringLocation(spec)
		switch currentOS {
		case "darwin":
			// Deliberately omit -w so Keychain attributes are checked without
			// reading or unlocking the secret value.
			_, stderr, exitCode, err := runSecurity("find-generic-password", "-s", spec.Service, "-a", spec.Account)
			if err == nil {
				res.Found = true
				res.Source = SourceKeychain
				res.Location = loc
				return res
			}
			if exitCode != 44 && !strings.Contains(strings.ToLower(stderr), "could not be found") {
				if errors.Is(err, fs.ErrNotExist) {
					res.KeyringError = fmt.Sprintf("%s: /usr/bin/security not found", loc)
				} else if exitCode > 0 {
					res.KeyringError = fmt.Sprintf("%s: keychain probe failed (exit %d)", loc, exitCode)
				} else {
					res.KeyringError = fmt.Sprintf("%s: keychain backend unavailable", loc)
				}
			}

		case "linux":
			if _, lpErr := lookPath("secret-tool"); lpErr != nil {
				res.KeyringError = fmt.Sprintf("%s: secret-tool not found; install libsecret-tools or use file-based token storage", loc)
			} else {
				stdout, stderr, exitCode, err := runSecretTool("search", "service", spec.Service, "username", spec.Account)
				if err == nil && len(bytes.TrimSpace(stdout)) > 0 {
					res.Found = true
					res.Source = SourceSecretService
					res.Location = loc
					return res
				}
				if err != nil {
					if !(exitCode == 1 && len(bytes.TrimSpace(stdout)) == 0 && strings.TrimSpace(stderr) == "") {
						if exitCode > 0 {
							res.KeyringError = fmt.Sprintf("%s: secret-tool search failed (exit %d); ensure a D-Bus session bus and Secret Service daemon are running (install libsecret-tools) or use file-based token storage", loc, exitCode)
						} else {
							res.KeyringError = fmt.Sprintf("%s: secret-tool backend unavailable; install libsecret-tools or use file-based token storage", loc)
						}
					}
				}
			}

		default:
			res.KeyringError = fmt.Sprintf("%s: keyring backend unsupported on %s", loc, currentOS)
		}
	}

	if spec.FilePath != "" {
		path, err := expandPath(spec.FilePath)
		if err != nil {
			res.FileError = fmt.Sprintf("%s: %v", SourceFile, err)
			return res
		}
		loc := fmt.Sprintf("%s (%s)", SourceFile, path)
		fi, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return res
		}
		if err != nil {
			res.FileError = fmt.Sprintf("%s: cannot stat file: %v", loc, err)
			return res
		}
		if err := validateFileInfo(fi, path, maxSize); err != nil {
			res.FileError = fmt.Sprintf("%s: %v", loc, err)
			return res
		}
		if fi.Mode().Perm()&0o077 != 0 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s has mode %04o; restrict it with `chmod 600`", path, fi.Mode().Perm()))
		}
		res.Found = true
		res.Source = SourceFile
		res.Location = loc
	}

	return res
}

// WriteExecFile atomically stages a 0600 credential file under
// paths.RunExecDir(runDir) named <execID>.<name>. Both execID and name must be
// single path-safe components without separators or traversal segments.
func WriteExecFile(runDir, execID, name string, data []byte) (hostPath string, fileName string, err error) {
	if strings.TrimSpace(runDir) == "" {
		return "", "", errors.New("runDir must not be empty")
	}
	if err := validateSegment("execID", execID); err != nil {
		return "", "", err
	}
	if err := validateSegment("name", name); err != nil {
		return "", "", err
	}

	execDir := paths.RunExecDir(runDir)
	if err := os.MkdirAll(execDir, 0o700); err != nil {
		return "", "", fmt.Errorf("create exec dir: %v", err)
	}

	fileName = execID + "." + name
	hostPath = filepath.Join(execDir, fileName)
	if err := atomicfile.Write(hostPath, data, 0o600); err != nil {
		return "", "", fmt.Errorf("write exec file %s: %v", fileName, err)
	}
	return hostPath, fileName, nil
}

func validateSegment(field, v string) error {
	if v == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	if v == "." || v == ".." || strings.Contains(v, "..") || strings.ContainsAny(v, `/\`) || strings.ContainsRune(v, 0) {
		return fmt.Errorf("%s contains invalid path characters", field)
	}
	return nil
}
