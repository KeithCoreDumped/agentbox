package session

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
)

// GatewayURL is the in-container address of the credential gateway.
const GatewayURL = "http://gw.agentbox:8080"

// credentialName matches forwarded variables that likely hold a secret.
// With the gateway on, any such variable it does not replace is withheld
// so no real credential reaches the workspace (docs/design/network-proxy.md §5).
var credentialName = regexp.MustCompile(`(?i)(_KEY|_TOKEN|_SECRET)$`)

// CodexCredential is the key the Codex config bridge resolved on the host.
type CodexCredential struct{ Endpoint, Env, Key string }

// Gateway is one session's credential substitution. The zero value with a
// no-op Revoke means the gateway is not in use.
type Gateway struct {
	Enabled  bool
	Env      []string // NAME=token or NAME=GatewayURL, for extraEnv
	Names    []string // replaced names, for the execution log
	Withheld []string // forwarded credential names not covered by the gateway
	Warnings []string
	Revoke   func()
}

// Filter drops withheld variables from environ before passthrough.
func (g Gateway) Filter(environ []string) []string {
	if len(g.Withheld) == 0 {
		return environ
	}
	drop := map[string]bool{}
	for _, n := range g.Withheld {
		drop[n] = true
	}
	var out []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if !drop[k] {
			out = append(out, kv)
		}
	}
	return out
}

type gatewayPlan struct {
	creds    []proxy.Credential
	urls     []string // names set to GatewayURL
	withheld []string
	warnings []string
}

// planGateway uses only built-in forwarded variables from the caller.
// An explicitly denied gateway URL leaves the associated credential withheld.
func planGateway(environ []string, wl config.EnvRules, codex *CodexCredential) gatewayPlan {
	env := map[string]string{}
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok && wl.GatewayEligible(k) {
			env[k] = v
		}
	}
	var p gatewayPlan
	skipAnthropic := env["CLAUDE_CODE_USE_BEDROCK"] != "" || env["CLAUDE_CODE_USE_VERTEX"] != ""
	if skipAnthropic {
		p.warnings = append(p.warnings, "gateway bypassed for Bedrock/Vertex")
	} else {
		anthropic := env["ANTHROPIC_BASE_URL"]
		if anthropic == "" {
			anthropic = "https://api.anthropic.com"
		}
		for _, x := range []struct{ name, style string }{{"ANTHROPIC_API_KEY", "api-key"}, {"ANTHROPIC_AUTH_TOKEN", "bearer"}} {
			if v := env[x.name]; v != "" && !wl.Denied("ANTHROPIC_BASE_URL") {
				p.creds = append(p.creds, proxy.Credential{Endpoint: anthropic, Value: v, Style: x.style, Env: x.name})
			}
		}
		if len(p.creds) > 0 || env["ANTHROPIC_BASE_URL"] != "" {
			p.urls = append(p.urls, "ANTHROPIC_BASE_URL")
		}
	}
	xai := env["GROK_XAI_API_BASE_URL"]
	if xai == "" {
		xai = env["XAI_API_BASE_URL"]
	}
	if xai == "" {
		xai = "https://api.x.ai/v1"
	}
	if v := env["XAI_API_KEY"]; v != "" && !wl.Denied("GROK_XAI_API_BASE_URL") {
		p.creds = append(p.creds, proxy.Credential{Endpoint: xai, Value: v, Style: "bearer", Env: "XAI_API_KEY"})
	}
	if !wl.Denied("GROK_XAI_API_BASE_URL") && (env["XAI_API_KEY"] != "" || env["GROK_XAI_API_BASE_URL"] != "" || env["XAI_API_BASE_URL"] != "") {
		p.urls = append(p.urls, "GROK_XAI_API_BASE_URL")
	}
	if env["XAI_API_BASE_URL"] != "" {
		p.urls = append(p.urls, "XAI_API_BASE_URL")
	}
	if codex != nil && codex.Key != "" {
		p.creds = append(p.creds, proxy.Credential{Endpoint: codex.Endpoint, Value: codex.Key, Style: "bearer", Env: codex.Env})
	}
	replaced := map[string]bool{}
	for _, c := range p.creds {
		replaced[c.Env] = true
	}
	for k, v := range env {
		if v == "" || replaced[k] || !credentialName.MatchString(k) {
			continue
		}
		// Bedrock/Vertex keep the existing Anthropic passthrough.
		if skipAnthropic && (strings.HasPrefix(k, "ANTHROPIC_") || strings.HasPrefix(k, "CLAUDE_")) {
			continue
		}
		p.withheld = append(p.withheld, k)
	}
	sort.Strings(p.withheld)
	return p
}

// PrepareGateway registers this session's tokens when the active proxy
// version has the gateway on. The caller holds the exec lock and must call
// Revoke before releasing it.
func PrepareGateway(c container.Info, id, cli string, environ []string, wl config.EnvRules, codex *CodexCredential) (Gateway, error) {
	g := Gateway{Revoke: func() {}}
	enabled, e := container.GatewayEnabled(c)
	if e != nil || !enabled {
		return g, e
	}
	p := planGateway(environ, wl, codex)
	tokens, revoke, e := container.RegisterGateway(c, id, cli, p.creds)
	if e != nil {
		return g, fmt.Errorf("cannot register gateway credentials: %w", e)
	}
	g.Enabled, g.Revoke, g.Withheld, g.Warnings = true, revoke, p.withheld, p.warnings
	for k, v := range tokens {
		g.Env = append(g.Env, k+"="+v)
		g.Names = append(g.Names, k)
	}
	for _, k := range p.urls {
		g.Env = append(g.Env, k+"="+GatewayURL)
		g.Names = append(g.Names, k)
	}
	sort.Strings(g.Env)
	sort.Strings(g.Names)
	return g, nil
}
