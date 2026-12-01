package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/reserved"
	"github.com/KeithCoreDumped/agentbox/internal/session/envrules"
)

// Lists contains the settings that can be supplied by either configuration file.
type Lists struct {
	Session SessionLists `toml:"session"`
	Routing Routing      `toml:"routing"`
}

type SessionLists struct {
	Env            []string       `toml:"env"`
	ClaudeSettings ClaudeSettings `toml:"claude_settings"`
	CodexConfig    CodexConfig    `toml:"codex_config"`
	GrokConfig     GrokConfig     `toml:"grok_config"`
	AgySettings    AgySettings    `toml:"agy_settings"`
}

var builtinEnv, neverEnv = envrules.BuiltIn()

// EnvRules selects incoming host variables. Patterns ending in * match prefixes.
type EnvRules struct {
	Allow []string
	Deny  []string
}

func (c Config) EnvRules() EnvRules {
	rules := EnvRules{Allow: c.Session.Env}
	if len(c.lists) > 0 {
		rules.Deny = c.lists[0].denials
	}
	return rules
}

func (r EnvRules) Denied(name string) bool {
	return matches(neverEnv, name) || matches(r.Deny, name)
}

func (r EnvRules) Allows(name string) bool {
	return !r.Denied(name) && matches(r.Allow, name)
}

// GatewayEligible excludes variables explicitly added by a user.
func (r EnvRules) GatewayEligible(name string) bool {
	return r.Allows(name) && matches(builtinEnv, name)
}

// covers reports whether pattern matches the whole target, where target
// may itself denote a prefix.
func covers(pattern, target string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(target, prefix)
	}
	return pattern == target
}

func matches(patterns []string, target string) bool {
	return slices.ContainsFunc(patterns, func(pattern string) bool { return covers(pattern, target) })
}

type listSpec struct {
	name     string
	entries  []string
	reserved func(string) bool
}

func (l Lists) specs() []listSpec {
	out := []listSpec{
		{"session.env", l.Session.Env, func(s string) bool { return matches(neverEnv, s) }},
		{"session.claude_settings.keys", l.Session.ClaudeSettings.Keys, reserved.Claude},
		{"session.codex_config.keys", l.Session.CodexConfig.Keys, reserved.Codex},
		{"session.grok_config.keys", l.Session.GrokConfig.Keys, reserved.Grok},
		{"session.agy_settings.keys", l.Session.AgySettings.Keys, reserved.Agy},
	}
	for _, cli := range slices.Sorted(maps.Keys(builtinLists.Routing.HostCommands)) {
		out = append(out, listSpec{"routing.host_commands." + cli, l.Routing.HostCommands[cli], nil})
	}
	return out
}

func (l Lists) Validate() []error {
	var errs []error
	for _, cli := range slices.Sorted(maps.Keys(l.Routing.HostCommands)) {
		if _, ok := builtinLists.Routing.HostCommands[cli]; !ok {
			errs = append(errs, fmt.Errorf("routing.host_commands.%s: unknown CLI", cli))
		}
	}
	for _, spec := range l.specs() {
		for _, entry := range spec.entries {
			value, deny := strings.CutPrefix(entry, "!")
			prefix := strings.TrimSuffix(value, "*")
			if strings.TrimSpace(prefix) == "" || strings.HasPrefix(value, "!") || strings.Contains(prefix, "*") ||
				(spec.name != "session.env" && strings.Contains(value, "*")) ||
				(spec.name == "session.env" && strings.ContainsAny(prefix, "=\x00 \t\r\n")) {
				errs = append(errs, fmt.Errorf("%s: invalid list entry %q", spec.name, entry))
				continue
			}
			if !deny && spec.reserved != nil && spec.reserved(value) {
				errs = append(errs, fmt.Errorf("%s: key %q is reserved", spec.name, value))
			}
		}
	}
	return errs
}

type ListEntry struct {
	Value    string
	Source   string
	DeniedBy string
}

type ListResult struct {
	Name    string
	Entries []ListEntry
	Info    []string
	denials []string
}

func (c Config) ListResults() []ListResult { return c.lists }

// WithWorkspace applies validated workspace lists to the loaded global configuration.
func (c Config) WithWorkspace(local Lists) Config {
	global, workspace := c.global.specs(), local.specs()
	c.Routing = Routing{HostCommands: make(map[string][]string)}
	c.lists = nil
	for i, spec := range builtinLists.specs() {
		result, values := mergeList(spec, global[i].entries, workspace[i].entries)
		c.lists = append(c.lists, result)
		switch spec.name {
		case "session.env":
			c.Session.Env = values
		case "session.claude_settings.keys":
			c.Session.ClaudeSettings.Keys = values
		case "session.codex_config.keys":
			c.Session.CodexConfig.Keys = values
		case "session.grok_config.keys":
			c.Session.GrokConfig.Keys = values
		case "session.agy_settings.keys":
			c.Session.AgySettings.Keys = values
		default:
			c.Routing.HostCommands[strings.TrimPrefix(spec.name, "routing.host_commands.")] = values
		}
	}
	return c
}

func mergeList(spec listSpec, global, local []string) (ListResult, []string) {
	result := ListResult{Name: spec.name}
	seen := map[string]bool{}
	add := func(value, source string) {
		if !seen[value] {
			result.Entries = append(result.Entries, ListEntry{Value: value, Source: source})
			seen[value] = true
		}
	}
	for _, value := range spec.entries {
		add(value, "built-in")
	}
	layers := []struct {
		source string
		values []string
	}{{"global", global}, {"workspace", local}}
	for _, layer := range layers {
		for _, value := range layer.values {
			if !strings.HasPrefix(value, "!") {
				if matches(spec.entries, value) {
					result.Info = append(result.Info, fmt.Sprintf("%s: %q repeats a built-in entry", layer.source, value))
				}
				add(value, layer.source)
			}
		}
	}
	candidates := len(result.Entries)
	for _, layer := range layers {
		for _, entry := range layer.values {
			value, deny := strings.CutPrefix(entry, "!")
			if !deny {
				continue
			}
			alreadyDenied := matches(result.denials, value)
			result.denials = append(result.denials, value)
			if slices.Contains(layer.values, value) {
				result.Info = append(result.Info, fmt.Sprintf("%s: %q is both added and denied", layer.source, value))
			}
			if spec.reserved != nil && spec.reserved(value) {
				result.Info = append(result.Info, fmt.Sprintf("%s: %q already blocked by a built-in rule", layer.source, entry))
				continue
			}
			matched := false
			partialSource := ""
			for i, candidate := range result.Entries[:candidates] {
				if covers(value, candidate.Value) {
					matched = true
					if candidate.DeniedBy == "" {
						result.Entries[i].DeniedBy = layer.source
					}
				} else if partialSource == "" && covers(candidate.Value, value) {
					partialSource = candidate.Source
				}
			}
			// A narrower denial removes names from the prefix at runtime.
			// Keep the allowed prefix and display the denied portion alongside it.
			if partialSource != "" && !alreadyDenied && !seen[value] {
				add(value, partialSource)
				result.Entries[len(result.Entries)-1].DeniedBy = layer.source
			}
			if !matched && partialSource == "" {
				result.Info = append(result.Info, fmt.Sprintf("%s: %q matches no built-in or added entry", layer.source, entry))
			}
		}
	}
	var effective []string
	for _, entry := range result.Entries {
		if entry.DeniedBy == "" {
			effective = append(effective, entry.Value)
		}
	}
	return result, effective
}
