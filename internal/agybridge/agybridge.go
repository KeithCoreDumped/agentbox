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

	// KeychainService and KeychainAccount identify agy's keyring slot.
	KeychainService = "gemini"
	KeychainAccount = "antigravity"
	// KeyringPrefix is the zalando/go-keyring base64 payload prefix.
	KeyringPrefix = "go-keyring-base64:"

	// GuestOAuthTokenPath is the $HOME-relative token path inside the container.
	GuestOAuthTokenPath = ".gemini/antigravity-cli/antigravity-oauth-token"
	// HostOAuthTokenRel is the $HOME-relative fallback token file on the host.
	HostOAuthTokenRel = ".gemini/antigravity-cli/antigravity-oauth-token"
	// HostSettingsRel is the $HOME-relative agy settings file on the host.
	HostSettingsRel = ".gemini/antigravity-cli/settings.json"

	// OAuthExecFileSuffix is the per-session staged OAuth token filename suffix.
	OAuthExecFileSuffix = "agy-oauth-token"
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
)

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

// OAuthSpec returns the oauthbridge.Spec for locating agy's host OAuth token.
func OAuthSpec(home string) oauthbridge.Spec {
	var filePath string
	if h := resolveHome(home); h != "" {
		filePath = filepath.Join(h, filepath.FromSlash(HostOAuthTokenRel))
	}
	return oauthbridge.Spec{
		Service:       KeychainService,
		Account:       KeychainAccount,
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

// LoadOAuth reads and validates the host agy OAuth credential. Result.Raw is
// preserved verbatim (exact bytes, no field reassembly).
func LoadOAuth(home string, input ...*hostinput.Reader) (oauthbridge.Result, error) {
	spec := OAuthSpec(home)
	spec.Input = hostinput.First(input)
	res, err := readOAuth(spec)
	if err != nil {
		return oauthbridge.Result{}, fmt.Errorf("cannot load agy OAuth credential (%w); sign in on the host with `agy` or set GEMINI_API_KEY", err)
	}
	if err := ValidateOAuthToken(res.Raw); err != nil {
		return oauthbridge.Result{}, fmt.Errorf("agy OAuth credential from %s is invalid: %w; sign in on the host with a personal consumer account using `agy` or set GEMINI_API_KEY", res.Location, err)
	}
	return res, nil
}

// ProbeOAuth checks whether a host agy OAuth credential is present without
// reading secret values.
func ProbeOAuth(home string, input ...*hostinput.Reader) oauthbridge.ProbeResult {
	spec := OAuthSpec(home)
	spec.Input = hostinput.First(input)
	return probeOAuth(spec)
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
