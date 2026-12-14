// Package agybridge handles Antigravity CLI (agy) authentication mode
// selection, OAuth credential loading and validation, host settings.json
// projection, approval defaults, and unsupported argv warnings for managed
// sessions.
package agybridge

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/oauthbridge"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/reserved"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

const (
	// AuthAPIKey selects Gemini API key authentication (GEMINI_API_KEY).
	AuthAPIKey = "api-key"
	// AuthOAuth selects host OAuth credential passthrough.
	AuthOAuth = "oauth"
	// APIKeyEnv is the only variable that selects API key mode.
	APIKeyEnv = "GEMINI_API_KEY"

	// KeychainService and KeychainAccount identify agy's legacy keyring slot;
	// UnifiedKeychainAccount is the slot used under unified login.
	KeychainService        = "gemini"
	KeychainAccount        = "antigravity"
	UnifiedKeychainAccount = "antigravity-unified"
	// KeyringPrefix is the zalando/go-keyring base64 payload prefix.
	KeyringPrefix = "go-keyring-base64:"

	// LoginLegacy and LoginUnified name agy's two OAuth storage layouts.
	// agy (>= 1.5.30) uses the unified layout whenever the unified session
	// marker exists, whatever its content, unless AGY_UNIFIED_LOGIN=false;
	// in that layout it reads only the -unified token and ignores the
	// legacy one. agy 1.5.29 and earlier ignore the unified files entirely.
	LoginLegacy  = "legacy"
	LoginUnified = "unified"
	// UnifiedLoginEnv is agy's override; only "false" changes the mode.
	UnifiedLoginEnv = "AGY_UNIFIED_LOGIN"
	// MinUnifiedVersion is the first agy release that reads unified files.
	MinUnifiedVersion = "1.5.30"

	// GuestOAuthTokenPath is the $HOME-relative legacy token path inside the
	// container; the host fallback file uses the same relative path.
	GuestOAuthTokenPath = ".gemini/antigravity-cli/antigravity-oauth-token"
	// GuestUnifiedOAuthTokenPath is the unified-login token path.
	GuestUnifiedOAuthTokenPath = ".gemini/antigravity-cli/antigravity-oauth-token-unified"
	// GuestUnifiedSessionPath is the unified-login mode marker. Only its
	// existence matters to agy; Agentbox stages it empty.
	GuestUnifiedSessionPath = ".gemini/antigravity-cli/antigravity-oauth-token-unified-session"
	// HostOAuthTokenRel is the $HOME-relative fallback token file on the host.
	HostOAuthTokenRel = GuestOAuthTokenPath
	// HostUnifiedOAuthTokenRel is the unified-login token file on the host.
	HostUnifiedOAuthTokenRel = GuestUnifiedOAuthTokenPath
	// HostUnifiedSessionRel is the unified-login marker on the host.
	HostUnifiedSessionRel = GuestUnifiedSessionPath
	// HostSettingsRel is the $HOME-relative agy settings file on the host.
	HostSettingsRel = ".gemini/antigravity-cli/settings.json"

	// OAuthExecFileSuffix is the per-session staged OAuth token filename suffix.
	OAuthExecFileSuffix = "agy-oauth-token"
	// UnifiedSessionExecFileSuffix is the per-session staged empty marker.
	UnifiedSessionExecFileSuffix = "agy-unified-session"
	// SettingsExecFileSuffix is the per-session staged settings filename suffix.
	SettingsExecFileSuffix = "agy-settings.json"

	// ApprovalKey and ApprovalAlwaysProceed configure full-access tool approval.
	ApprovalKey           = "toolPermission"
	ApprovalAlwaysProceed = "always-proceed"

	// ModelProviderKey and ModelProviderGemini configure API-key mode.
	ModelProviderKey    = "modelProvider"
	ModelProviderGemini = "gemini"

	// maxSettingsSize bounds the host settings.json read.
	maxSettingsSize = 1 << 20
)

// Package-level hooks overridden in unit tests.
var (
	readOAuth  = oauthbridge.Read
	probeOAuth = oauthbridge.Probe
	hostGetenv = os.Getenv
)

// GuestCredentialPaths lists every $HOME-relative credential path Agentbox
// may stage for agy in either login mode. Sessions clean up all of them so
// that residue from a session in the other mode cannot steer agy.
func GuestCredentialPaths() []string {
	return []string{GuestOAuthTokenPath, GuestUnifiedOAuthTokenPath, GuestUnifiedSessionPath}
}

// LoginMode reports which OAuth storage layout host agy uses: unified when
// the unified session marker exists (any content) and AGY_UNIFIED_LOGIN is
// not "false", legacy otherwise. A marker that exists but cannot be
// inspected safely is an error rather than a guess.
func LoginMode(home string, getenv func(string) string, input ...*hostinput.Reader) (string, error) {
	if getenv != nil && strings.TrimSpace(getenv(UnifiedLoginEnv)) == "false" {
		return LoginLegacy, nil
	}
	h := resolveHome(home)
	if h == "" {
		return LoginLegacy, nil
	}
	marker := filepath.Join(h, filepath.FromSlash(HostUnifiedSessionRel))
	err := hostinput.First(input).Check(marker, hostinput.MaxConfigSize)
	if errors.Is(err, fs.ErrNotExist) {
		return LoginLegacy, nil
	}
	if err != nil {
		return "", fmt.Errorf("cannot inspect agy unified login marker %s: %w", marker, err)
	}
	return LoginUnified, nil
}

// FixedEnv returns the environment variables Agentbox always injects for
// managed agy sessions.
func FixedEnv() []string {
	return []string{
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1",
		"AGY_CLI_DISABLE_AUTO_UPDATE=true",
	}
}

// DeniedKey reports whether a settings key is reserved by Agentbox.
func DeniedKey(key string) bool { return reserved.Agy(key) }

func resolveHome(home string) string {
	if home != "" {
		return home
	}
	h, _ := os.UserHomeDir()
	return h
}

// OAuthSpec returns the oauthbridge.Spec for locating agy's host OAuth token
// in the given login mode. The modes never fall back to each other: a stale
// credential of the inactive mode must not be delivered.
func OAuthSpec(home, mode string) oauthbridge.Spec {
	account, rel := KeychainAccount, HostOAuthTokenRel
	if mode == LoginUnified {
		account, rel = UnifiedKeychainAccount, HostUnifiedOAuthTokenRel
	}
	var filePath string
	if h := resolveHome(home); h != "" {
		filePath = filepath.Join(h, filepath.FromSlash(rel))
	}
	return oauthbridge.Spec{
		Service:       KeychainService,
		Account:       account,
		FilePath:      filePath,
		KeyringPrefix: KeyringPrefix,
	}
}

// HostSettingsPath returns the host path to agy's settings.json.
func HostSettingsPath(home string) string {
	return filepath.Join(resolveHome(home), filepath.FromSlash(HostSettingsRel))
}

// AuthMode selects between API key mode and OAuth mode. Only a non-empty
// GEMINI_API_KEY activates API key mode; GOOGLE_API_KEY is ignored because
// agy does not accept it.
func AuthMode(getenv func(string) string) string {
	if getenv != nil && strings.TrimSpace(getenv(APIKeyEnv)) != "" {
		return AuthAPIKey
	}
	return AuthOAuth
}

// ValidateOAuthToken validates the structure of an agy OAuth token JSON
// payload without mutating it. Errors report only field names and never echo
// token values or raw payload content.
func ValidateOAuthToken(raw []byte) error {
	var top map[string]any
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return errors.New("invalid agy OAuth token: top-level value must be a JSON object")
	}

	authMethodRaw, ok := top["auth_method"]
	if !ok {
		return errors.New(`invalid agy OAuth token: missing field "auth_method"`)
	}
	authMethod, ok := authMethodRaw.(string)
	if !ok || strings.TrimSpace(authMethod) == "" {
		return errors.New(`invalid agy OAuth token: field "auth_method" must be a non-empty string`)
	}
	if authMethod != "consumer" {
		return errors.New(`unsupported agy OAuth account type in field "auth_method": only personal consumer accounts are supported; accounts with rotating refresh tokens are unsupported`)
	}

	tokenRaw, ok := top["token"]
	if !ok {
		return errors.New(`invalid agy OAuth token: missing field "token"`)
	}
	tokenObj, ok := tokenRaw.(map[string]any)
	if !ok || tokenObj == nil {
		return errors.New(`invalid agy OAuth token: field "token" must be a JSON object`)
	}

	accessRaw, ok := tokenObj["access_token"]
	access, isStr := accessRaw.(string)
	if !ok || !isStr || strings.TrimSpace(access) == "" {
		return errors.New(`invalid agy OAuth token: field "token.access_token" must be a non-empty string`)
	}

	refreshRaw, ok := tokenObj["refresh_token"]
	refresh, isStr := refreshRaw.(string)
	if !ok || !isStr || strings.TrimSpace(refresh) == "" {
		return errors.New(`invalid agy OAuth token: field "token.refresh_token" must be a non-empty string`)
	}

	return nil
}

// Credential is a validated host agy OAuth credential and the login mode it
// belongs to, which decides where it is staged in the container.
type Credential struct {
	oauthbridge.Result
	Mode string
}

// LoadOAuth detects the host login mode, then reads and validates that
// mode's agy OAuth credential. Result.Raw is preserved verbatim (exact
// bytes, no field reassembly).
func LoadOAuth(home string, input ...*hostinput.Reader) (Credential, error) {
	in := hostinput.First(input)
	mode, err := LoginMode(home, hostGetenv, in)
	if err != nil {
		return Credential{}, fmt.Errorf("cannot load agy OAuth credential (%w); sign in on the host with `agy` or set GEMINI_API_KEY", err)
	}
	spec := OAuthSpec(home, mode)
	spec.Input = in
	res, err := readOAuth(spec)
	if err != nil {
		return Credential{}, fmt.Errorf("cannot load agy OAuth credential for %s login (%w); sign in on the host with `agy` or set GEMINI_API_KEY", mode, err)
	}
	if err := ValidateOAuthToken(res.Raw); err != nil {
		return Credential{}, fmt.Errorf("agy OAuth credential (%s login) from %s is invalid: %w; sign in on the host with a personal consumer account using `agy` or set GEMINI_API_KEY", mode, res.Location, err)
	}
	return Credential{Result: res, Mode: mode}, nil
}

// ProbeOAuth detects the host login mode and checks whether that mode's agy
// OAuth credential is present without reading secret values. A marker that
// cannot be inspected is reported as a file error.
func ProbeOAuth(home string, input ...*hostinput.Reader) (string, oauthbridge.ProbeResult) {
	in := hostinput.First(input)
	mode, err := LoginMode(home, hostGetenv, in)
	if err != nil {
		return "", oauthbridge.ProbeResult{FileError: err.Error()}
	}
	spec := OAuthSpec(home, mode)
	spec.Input = in
	return mode, probeOAuth(spec)
}

// CallerSettings reports whether the caller's argv already carries --settings
// (space-separated or = form), scanning only up to a `--` separator.
func CallerSettings(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--settings" || strings.HasPrefix(a, "--settings=") {
			return true
		}
	}
	return false
}

// Project reads the host agy settings.json (a missing file yields an empty
// projection) and copies the allowlisted top-level keys. Reserved keys are
// skipped with a warning naming only the key. Parse errors report path and
// line:col and never echo values.
func Project(path string, keys []string, input ...*hostinput.Reader) (projection map[string]any, warnings []string, err error) {
	data, err := hostinput.ReadFile(hostinput.First(input), path, hostinput.MaxConfigSize)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return map[string]any{}, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("cannot read %s: %v", path, err)
	}
	if len(data) > maxSettingsSize {
		return nil, nil, fmt.Errorf("%s is larger than %d bytes", path, maxSettingsSize)
	}
	var host map[string]any
	if err := json.Unmarshal(data, &host); err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			line, col := jsonPosition(data, syntax.Offset)
			return nil, nil, fmt.Errorf("cannot parse %s:%d:%d as JSON", path, line, col)
		}
		return nil, nil, fmt.Errorf("cannot parse %s as JSON", path)
	}
	if host == nil {
		return nil, nil, fmt.Errorf("cannot parse %s as a JSON object", path)
	}
	projection = map[string]any{}
	for _, k := range keys {
		if DeniedKey(k) {
			warnings = append(warnings, fmt.Sprintf("session.agy_settings key %q is reserved by Agentbox and is not projected", k))
			continue
		}
		v, ok := host[k]
		if !ok {
			continue
		}
		projection[k] = v
	}
	return projection, warnings, nil
}

func jsonPosition(data []byte, offset int64) (int, int) {
	line, col := 1, 1
	for i := int64(0); i < offset && i < int64(len(data)); i++ {
		if data[i] == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return line, col
}

// ApplyDefaults writes Agentbox's approval and API-key provider defaults into
// projection. In ask mode (fullAccess == false), toolPermission is left unset.
func ApplyDefaults(projection map[string]any, fullAccess bool, apiKeyMode bool) {
	if fullAccess {
		projection[ApprovalKey] = ApprovalAlwaysProceed
	}
	if apiKeyMode {
		projection[ModelProviderKey] = ModelProviderGemini
	}
}

// SkippedKeys returns the sorted deduplicated list of settings keys that would
// have been projected or written when the caller yields via --settings.
func SkippedKeys(keys []string, fullAccess bool, apiKeyMode bool) []string {
	seen := make(map[string]bool, len(keys)+2)
	var out []string
	add := func(k string) {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for _, k := range keys {
		if !DeniedKey(k) {
			add(k)
		}
	}
	if fullAccess {
		add(ApprovalKey)
	}
	if apiKeyMode {
		add(ModelProviderKey)
	}
	sort.Strings(out)
	return out
}

// WriteSettingsFile atomically writes projection as 0600 JSON to
// exec/<execID>.agy-settings.json of the container-writable run directory
// rw and returns its rw-relative name and guest path.
func WriteSettingsFile(rw *rundir.Dir, execID string, projection map[string]any) (rel, guestPath string, err error) {
	data, err := json.Marshal(projection)
	if err != nil {
		return "", "", fmt.Errorf("cannot encode agy settings projection: %v", err)
	}
	fileName := execID + "." + SettingsExecFileSuffix
	rel = paths.GuestExecDirName + "/" + fileName
	if err := rw.WriteFile(rel, data, 0o600); err != nil {
		return "", "", err
	}
	guestPath = paths.GuestExecDir + "/" + fileName
	return rel, guestPath, nil
}

// ArgWarnings flags caller argv tokens that are not supported in managed
// sessions, scanning literal tokens up to `--`. Warnings are deduplicated and
// never echo arbitrary argv values.
func ArgWarnings(args []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(msg string) {
		if !seen[msg] {
			seen[msg] = true
			out = append(out, msg)
		}
	}
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "remote-control" || a == "mic-serve" {
			add(fmt.Sprintf("agy %s is not supported in managed sessions and may fail", a))
			continue
		}
		if name, _, _ := strings.Cut(a, "="); name == "--remote-control" || name == "--remote-agent" {
			add(fmt.Sprintf("agy %s is not supported in managed sessions and may fail", name))
		}
	}
	return out
}
