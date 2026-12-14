package agybridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/oauthbridge"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/rundir"
)

func TestFixedEnvAndPaths(t *testing.T) {
	wantEnv := []string{
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1",
		"AGY_CLI_DISABLE_AUTO_UPDATE=true",
	}
	if got := FixedEnv(); !reflect.DeepEqual(got, wantEnv) {
		t.Fatalf("FixedEnv() = %v, want %v", got, wantEnv)
	}

	home := filepath.Join("/tmp", "agy-home-test")
	spec := OAuthSpec(home, LoginLegacy)
	if spec.Service != KeychainService || spec.Account != KeychainAccount || spec.KeyringPrefix != KeyringPrefix {
		t.Fatalf("unexpected OAuthSpec: %+v", spec)
	}
	wantTokenPath := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if spec.FilePath != wantTokenPath {
		t.Fatalf("OAuthSpec.FilePath = %q, want %q", spec.FilePath, wantTokenPath)
	}
	uspec := OAuthSpec(home, LoginUnified)
	if uspec.Service != KeychainService || uspec.Account != "antigravity-unified" || uspec.KeyringPrefix != KeyringPrefix {
		t.Fatalf("unexpected unified OAuthSpec: %+v", uspec)
	}
	wantUnified := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token-unified")
	if uspec.FilePath != wantUnified {
		t.Fatalf("unified OAuthSpec.FilePath = %q, want %q", uspec.FilePath, wantUnified)
	}
	wantGuest := []string{
		".gemini/antigravity-cli/antigravity-oauth-token",
		".gemini/antigravity-cli/antigravity-oauth-token-unified",
		".gemini/antigravity-cli/antigravity-oauth-token-unified-session",
	}
	if got := GuestCredentialPaths(); !reflect.DeepEqual(got, wantGuest) {
		t.Fatalf("GuestCredentialPaths() = %v, want %v", got, wantGuest)
	}
	wantSettings := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	if got := HostSettingsPath(home); got != wantSettings {
		t.Fatalf("HostSettingsPath() = %q, want %q", got, wantSettings)
	}
}

func TestAuthMode(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "empty env defaults to oauth",
			env:  map[string]string{},
			want: AuthOAuth,
		},
		{
			name: "whitespace GEMINI_API_KEY defaults to oauth",
			env:  map[string]string{"GEMINI_API_KEY": "   \t "},
			want: AuthOAuth,
		},
		{
			name: "GEMINI_API_KEY selects api-key",
			env:  map[string]string{"GEMINI_API_KEY": "AIza-test-key"},
			want: AuthAPIKey,
		},
		{
			name: "GOOGLE_API_KEY alone stays oauth",
			env:  map[string]string{"GOOGLE_API_KEY": "AIza-google-only"},
			want: AuthOAuth,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := AuthMode(func(k string) string { return tc.env[k] })
			if got != tc.want {
				t.Fatalf("AuthMode() = %q, want %q", got, tc.want)
			}
		})
	}
	if got := AuthMode(nil); got != AuthOAuth {
		t.Fatalf("AuthMode(nil) = %q, want %q", got, AuthOAuth)
	}
}

func TestValidateOAuthToken(t *testing.T) {
	validWithExtras := []byte(`{
		"auth_method": "consumer",
		"id_token_email": "user@example.com",
		"unknown_future_field": {"nested": [1, 2, 3]},
		"token": {
			"access_token": "ya29.secret-access-token",
			"refresh_token": "1//secret-refresh-token",
			"expiry": "2026-12-01T00:00:00Z",
			"expires_in": 3599,
			"token_type": "Bearer",
			"extra_token_field": true
		}
	}`)
	if err := ValidateOAuthToken(validWithExtras); err != nil {
		t.Fatalf("ValidateOAuthToken(valid) unexpected error: %v", err)
	}

	secretAccess := "ya29.SUPER_SECRET_ACCESS_VALUE"
	secretRefresh := "1//SUPER_SECRET_REFRESH_VALUE"
	secretEnterprise := "enterprise-secret-tenant-id"

	invalidCases := []struct {
		name        string
		raw         string
		wantSubstrs []string
		forbid      []string
	}{
		{
			name:        "bad json",
			raw:         `{"token": "` + secretAccess,
			wantSubstrs: []string{"JSON object"},
			forbid:      []string{secretAccess},
		},
		{
			name:        "json array not object",
			raw:         `["` + secretAccess + `"]`,
			wantSubstrs: []string{"JSON object"},
			forbid:      []string{secretAccess},
		},
		{
			name:        "json null not object",
			raw:         `null`,
			wantSubstrs: []string{"JSON object"},
		},
		{
			name:        "missing auth_method",
			raw:         `{"token":{"access_token":"` + secretAccess + `","refresh_token":"` + secretRefresh + `"}}`,
			wantSubstrs: []string{"auth_method"},
			forbid:      []string{secretAccess, secretRefresh},
		},
		{
			name:        "non-consumer auth_method",
			raw:         `{"auth_method":"` + secretEnterprise + `","token":{"access_token":"` + secretAccess + `","refresh_token":"` + secretRefresh + `"}}`,
			wantSubstrs: []string{"auth_method", "consumer", "rotating refresh"},
			forbid:      []string{secretEnterprise, secretAccess, secretRefresh},
		},
		{
			name:        "missing token object",
			raw:         `{"auth_method":"consumer"}`,
			wantSubstrs: []string{"token"},
		},
		{
			name:        "token not object",
			raw:         `{"auth_method":"consumer","token":"` + secretAccess + `"}`,
			wantSubstrs: []string{"token"},
			forbid:      []string{secretAccess},
		},
		{
			name:        "missing access_token",
			raw:         `{"auth_method":"consumer","token":{"refresh_token":"` + secretRefresh + `"}}`,
			wantSubstrs: []string{"token.access_token"},
			forbid:      []string{secretRefresh},
		},
		{
			name:        "empty access_token",
			raw:         `{"auth_method":"consumer","token":{"access_token":"   ","refresh_token":"` + secretRefresh + `"}}`,
			wantSubstrs: []string{"token.access_token"},
			forbid:      []string{secretRefresh},
		},
		{
			name:        "missing refresh_token",
			raw:         `{"auth_method":"consumer","token":{"access_token":"` + secretAccess + `"}}`,
			wantSubstrs: []string{"token.refresh_token"},
			forbid:      []string{secretAccess},
		},
		{
			name:        "empty refresh_token",
			raw:         `{"auth_method":"consumer","token":{"access_token":"` + secretAccess + `","refresh_token":""}}`,
			wantSubstrs: []string{"token.refresh_token"},
			forbid:      []string{secretAccess},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateOAuthToken([]byte(tc.raw))
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			msg := err.Error()
			for _, sub := range tc.wantSubstrs {
				if !strings.Contains(msg, sub) {
					t.Errorf("error %q missing expected substring %q", msg, sub)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(msg, bad) {
					t.Errorf("error %q leaked secret %q", msg, bad)
				}
			}
		})
	}
}

func TestLoadOAuthPreservesExactBytesAndWrapsErrors(t *testing.T) {
	origRead := readOAuth
	origProbe := probeOAuth
	t.Cleanup(func() {
		readOAuth = origRead
		probeOAuth = origProbe
	})
	home := t.TempDir()

	raw := []byte("{\n  \"auth_method\": \"consumer\",\n  \"extra_unformatted\":   42,\n  \"token\": {\"access_token\": \"acc\", \"refresh_token\": \"ref\"}\n}\n")
	readOAuth = func(spec oauthbridge.Spec) (oauthbridge.Result, error) {
		return oauthbridge.Result{
			Source:   oauthbridge.SourceKeychain,
			Location: "oauth-keychain (gemini/antigravity)",
			Raw:      raw,
		}, nil
	}
	res, err := LoadOAuth(home)
	if err != nil {
		t.Fatalf("LoadOAuth() unexpected error: %v", err)
	}
	if !bytes.Equal(res.Raw, raw) {
		t.Fatalf("LoadOAuth() modified raw bytes: got %q, want %q", res.Raw, raw)
	}
	if res.Mode != LoginLegacy {
		t.Fatalf("LoadOAuth() mode = %q, want %q", res.Mode, LoginLegacy)
	}

	// Read failure wraps with actionable hint.
	readOAuth = func(spec oauthbridge.Spec) (oauthbridge.Result, error) {
		return oauthbridge.Result{}, oauthbridge.ErrNotFound
	}
	_, err = LoadOAuth(home)
	if err == nil {
		t.Fatalf("expected error on missing credential")
	}
	if !errors.Is(err, oauthbridge.ErrNotFound) {
		t.Errorf("expected wrapped ErrNotFound, got %v", err)
	}
	if !strings.Contains(err.Error(), "agy") || !strings.Contains(err.Error(), "GEMINI_API_KEY") || !strings.Contains(err.Error(), "legacy login") {
		t.Errorf("error %q missing actionable hint or login mode", err.Error())
	}

	// ProbeOAuth delegates to probeOAuth with OAuthSpec.
	var gotSpec oauthbridge.Spec
	probeOAuth = func(spec oauthbridge.Spec) oauthbridge.ProbeResult {
		gotSpec = spec
		return oauthbridge.ProbeResult{Found: true, Source: oauthbridge.SourceKeychain}
	}
	mode, pr := ProbeOAuth(home)
	if mode != LoginLegacy || !pr.Found || gotSpec.Service != KeychainService || gotSpec.Account != KeychainAccount {
		t.Fatalf("unexpected ProbeOAuth mode=%q result=%+v spec=%+v", mode, pr, gotSpec)
	}
}

func writeUnifiedMarker(t *testing.T, home string, data []byte) {
	t.Helper()
	p := filepath.Join(home, filepath.FromSlash(HostUnifiedSessionRel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoginMode(t *testing.T) {
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == UnifiedLoginEnv {
				return v
			}
			return ""
		}
	}
	tests := []struct {
		name   string
		marker []byte // nil: no marker
		env    string
		want   string
	}{
		{name: "no marker", want: LoginLegacy},
		{name: "no marker, env true", env: "true", want: LoginLegacy},
		{name: "empty marker", marker: []byte{}, want: LoginUnified},
		{name: "garbage marker", marker: []byte("garbage"), want: LoginUnified},
		{name: "marker, env true", marker: []byte{}, env: "true", want: LoginUnified},
		{name: "marker, env false", marker: []byte{}, env: "false", want: LoginLegacy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			if tt.marker != nil {
				writeUnifiedMarker(t, home, tt.marker)
			}
			got, err := LoginMode(home, env(tt.env))
			if err != nil || got != tt.want {
				t.Fatalf("LoginMode() = %q, %v; want %q", got, err, tt.want)
			}
		})
	}

	t.Run("marker that is a directory is an error", func(t *testing.T) {
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, filepath.FromSlash(HostUnifiedSessionRel)), 0o700); err != nil {
			t.Fatal(err)
		}
		if got, err := LoginMode(home, env("")); err == nil {
			t.Fatalf("LoginMode() = %q, want error", got)
		}
	})
}

func TestLoadOAuthUnifiedNoFallback(t *testing.T) {
	origRead, origProbe, origEnv := readOAuth, probeOAuth, hostGetenv
	t.Cleanup(func() { readOAuth, probeOAuth, hostGetenv = origRead, origProbe, origEnv })
	hostGetenv = func(string) string { return "" }
	home := t.TempDir()
	writeUnifiedMarker(t, home, nil)

	raw := []byte(`{"auth_method":"consumer","unified":true,"token":{"access_token":"acc","refresh_token":"ref"}}`)
	var specs []oauthbridge.Spec
	readOAuth = func(spec oauthbridge.Spec) (oauthbridge.Result, error) {
		specs = append(specs, spec)
		return oauthbridge.Result{Source: oauthbridge.SourceFile, Location: "oauth-file", Raw: raw}, nil
	}
	res, err := LoadOAuth(home)
	if err != nil {
		t.Fatalf("LoadOAuth() unexpected error: %v", err)
	}
	if res.Mode != LoginUnified || !bytes.Equal(res.Raw, raw) {
		t.Fatalf("LoadOAuth() = mode %q raw %q", res.Mode, res.Raw)
	}
	wantFile := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token-unified")
	if len(specs) != 1 || specs[0].Account != UnifiedKeychainAccount || specs[0].FilePath != wantFile {
		t.Fatalf("read specs = %+v, want one unified spec", specs)
	}

	// A missing unified credential never falls back to the legacy slot.
	specs = nil
	readOAuth = func(spec oauthbridge.Spec) (oauthbridge.Result, error) {
		specs = append(specs, spec)
		if spec.Account == KeychainAccount {
			return oauthbridge.Result{Source: oauthbridge.SourceKeychain, Raw: raw}, nil
		}
		return oauthbridge.Result{}, oauthbridge.ErrNotFound
	}
	_, err = LoadOAuth(home)
	if !errors.Is(err, oauthbridge.ErrNotFound) || !strings.Contains(err.Error(), "unified login") {
		t.Fatalf("LoadOAuth() err = %v, want unified ErrNotFound", err)
	}
	if len(specs) != 1 || specs[0].Account != UnifiedKeychainAccount {
		t.Fatalf("read specs = %+v, want only the unified slot", specs)
	}

	// AGY_UNIFIED_LOGIN=false on the host selects legacy despite the marker.
	hostGetenv = func(k string) string {
		if k == UnifiedLoginEnv {
			return "false"
		}
		return ""
	}
	var gotSpec oauthbridge.Spec
	probeOAuth = func(spec oauthbridge.Spec) oauthbridge.ProbeResult {
		gotSpec = spec
		return oauthbridge.ProbeResult{}
	}
	if mode, _ := ProbeOAuth(home); mode != LoginLegacy || gotSpec.Account != KeychainAccount {
		t.Fatalf("ProbeOAuth() mode=%q spec=%+v, want legacy", mode, gotSpec)
	}
}

func TestProject(t *testing.T) {
	t.Run("missing file returns empty projection", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "settings.json")
		proj, warnings, err := Project(missing, []string{"model"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(proj) != 0 || len(warnings) != 0 {
			t.Fatalf("got proj=%v warnings=%v, want empty", proj, warnings)
		}
	})

	t.Run("valid projection skips reserved keys with warning", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "settings.json")
		content := `{"model":"gemini-2.5-pro","theme":"dark","toolPermission":"strict","mcp":{"servers":{}},"ignored":"x"}`
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		proj, warnings, err := Project(p, []string{"model", "theme", "toolPermission", "mcp", "absent"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantProj := map[string]any{"model": "gemini-2.5-pro", "theme": "dark"}
		if !reflect.DeepEqual(proj, wantProj) {
			t.Fatalf("proj = %v, want %v", proj, wantProj)
		}
		if len(warnings) != 2 {
			t.Fatalf("warnings = %v, want 2 warnings", warnings)
		}
		for _, w := range warnings {
			if strings.Contains(w, "strict") || strings.Contains(w, "servers") {
				t.Errorf("warning leaked value: %q", w)
			}
		}
	})

	t.Run("malformed json reports path and line:col without value echo", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "settings.json")
		secretVal := "SUPER_SECRET_SETTING_VALUE"
		content := "{\n  \"model\": \"" + secretVal + "\",\n  \"broken\": \n}\n"
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := Project(p, []string{"model"})
		if err == nil {
			t.Fatalf("expected parse error")
		}
		msg := err.Error()
		if !strings.Contains(msg, p+":4:") {
			t.Errorf("error %q missing expected path and line:col", msg)
		}
		if strings.Contains(msg, secretVal) {
			t.Errorf("error %q leaked file value", msg)
		}
	})
}

func TestApplyDefaultsAndSkippedKeys(t *testing.T) {
	// full + api-key
	p := map[string]any{"model": "gemini-2.5-pro"}
	ApplyDefaults(p, true, true)
	if p[ApprovalKey] != ApprovalAlwaysProceed || p[ModelProviderKey] != ModelProviderGemini {
		t.Fatalf("ApplyDefaults(true, true) = %v", p)
	}

	// ask + oauth
	p = map[string]any{"model": "gemini-2.5-pro"}
	ApplyDefaults(p, false, false)
	if _, ok := p[ApprovalKey]; ok {
		t.Fatalf("ask mode should not set %s: %v", ApprovalKey, p)
	}
	if _, ok := p[ModelProviderKey]; ok {
		t.Fatalf("oauth mode should not set %s: %v", ModelProviderKey, p)
	}

	// ask + api-key
	p = map[string]any{}
	ApplyDefaults(p, false, true)
	if _, ok := p[ApprovalKey]; ok {
		t.Fatalf("ask mode should not set %s: %v", ApprovalKey, p)
	}
	if p[ModelProviderKey] != ModelProviderGemini {
		t.Fatalf("api-key mode should set %s: %v", ModelProviderKey, p)
	}

	// SkippedKeys combinations
	cases := []struct {
		name       string
		keys       []string
		fullAccess bool
		apiKeyMode bool
		want       []string
	}{
		{
			name:       "full + api-key",
			keys:       []string{"model", "toolPermission", "model"},
			fullAccess: true,
			apiKeyMode: true,
			want:       []string{"model", "modelProvider", "toolPermission"},
		},
		{
			name:       "full + oauth",
			keys:       []string{"model"},
			fullAccess: true,
			apiKeyMode: false,
			want:       []string{"model", "toolPermission"},
		},
		{
			name:       "ask + api-key",
			keys:       []string{"model"},
			fullAccess: false,
			apiKeyMode: true,
			want:       []string{"model", "modelProvider"},
		},
		{
			name:       "ask + oauth",
			keys:       []string{"model", "sandbox"},
			fullAccess: false,
			apiKeyMode: false,
			want:       []string{"model"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SkippedKeys(tc.keys, tc.fullAccess, tc.apiKeyMode)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SkippedKeys() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCallerSettings(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"-p", "hi"}, false},
		{[]string{"--settings", "foo.json"}, true},
		{[]string{"--settings=foo.json"}, true},
		{[]string{"-p", "hi", "--", "--settings", "foo.json"}, false},
		{[]string{"--", "--settings=foo.json"}, false},
	}
	for _, tc := range cases {
		if got := CallerSettings(tc.args); got != tc.want {
			t.Errorf("CallerSettings(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestWriteSettingsFile(t *testing.T) {
	runDir := t.TempDir()
	execID := "exec-123"
	proj := map[string]any{
		"model":          "gemini-2.5-pro",
		ApprovalKey:      ApprovalAlwaysProceed,
		ModelProviderKey: ModelProviderGemini,
	}

	rw, err := rundir.Open(runDir)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	rel, guestPath, err := WriteSettingsFile(rw, execID, proj)
	if err != nil {
		t.Fatalf("WriteSettingsFile() error: %v", err)
	}
	hostPath := filepath.Join(runDir, rel)
	wantHost := filepath.Join(paths.RunExecDir(runDir), execID+"."+SettingsExecFileSuffix)
	if hostPath != wantHost {
		t.Errorf("hostPath = %q, want %q", hostPath, wantHost)
	}
	wantGuest := paths.GuestExecDir + "/" + execID + "." + SettingsExecFileSuffix
	if guestPath != wantGuest {
		t.Errorf("guestPath = %q, want %q", guestPath, wantGuest)
	}

	fi, err := os.Stat(hostPath)
	if err != nil {
		t.Fatalf("stat hostPath: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %04o, want 0600", fi.Mode().Perm())
	}

	data, err := os.ReadFile(hostPath)
	if err != nil {
		t.Fatalf("read hostPath: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal written settings: %v", err)
	}
	if !reflect.DeepEqual(decoded, proj) {
		t.Errorf("decoded = %v, want %v", decoded, proj)
	}
}

func TestArgWarnings(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		wantCount int
		wantTerms []string
	}{
		{
			name:      "acp is allowed",
			args:      []string{"acp", "--verbose"},
			wantCount: 0,
		},
		{
			name:      "all unsupported forms",
			args:      []string{"remote-control", "mic-serve", "--remote-control", "--remote-agent=foo"},
			wantCount: 4,
			wantTerms: []string{"remote-control", "mic-serve", "--remote-control", "--remote-agent"},
		},
		{
			name:      "equals form and deduplication",
			args:      []string{"--remote-control=abc", "--remote-control", "--remote-agent", "--remote-agent=xyz"},
			wantCount: 2,
			wantTerms: []string{"--remote-control", "--remote-agent"},
		},
		{
			name:      "tokens after double dash ignored",
			args:      []string{"-p", "hi", "--", "remote-control", "mic-serve", "--remote-control", "--remote-agent=1"},
			wantCount: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ArgWarnings(tc.args)
			if len(got) != tc.wantCount {
				t.Fatalf("ArgWarnings(%v) = %v (len %d), want len %d", tc.args, got, len(got), tc.wantCount)
			}
			joined := strings.Join(got, "\n")
			for _, term := range tc.wantTerms {
				if !strings.Contains(joined, term) {
					t.Errorf("warnings %q missing %q", joined, term)
				}
			}
			if strings.Contains(joined, "abc") || strings.Contains(joined, "xyz") || strings.Contains(joined, "foo") {
				t.Errorf("warnings leaked flag value: %q", joined)
			}
		})
	}
}

// A settings file name planted as a link to a host file is replaced, not
// followed, and the host file keeps its content.
func TestWriteSettingsFileReplacesPlantedLink(t *testing.T) {
	runDir, outside := t.TempDir(), t.TempDir()
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(runDir, "exec"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(runDir, "exec", "e1."+SettingsExecFileSuffix)); err != nil {
		t.Fatal(err)
	}
	rw, err := rundir.Open(runDir)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	rel, _, err := WriteSettingsFile(rw, "e1", map[string]any{"model": "m"})
	if err != nil {
		t.Fatalf("WriteSettingsFile: %v", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("host file changed: %q", b)
	}
	if fi, err := os.Lstat(filepath.Join(runDir, rel)); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("settings file = %v, %v; want a regular file", fi, err)
	}
}
