package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
)

const configUsage = "usage: agentbox config path|show|edit|check|apply"

func configPath() string { return filepath.Join(paths.ConfigDir(), "config.toml") }

// Proxy runtime operations; tests replace them so no sidecar is touched.
var (
	proxySupport  = container.CheckProxySupport
	proxyPlatform = func() error { return container.CheckGrantRequirements(grants.Grant{Network: "proxy"}) }
	proxyCheck    = container.ProxyCheck
	proxyRestart  = container.ProxyRestart
	proxyApplied  = container.ProxyApplied
)

// initConfig writes the commented template once; an existing file is kept.
func initConfig(path string, stdout, stderr io.Writer) int {
	created, err := writeConfigTemplate(path)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if !created {
		fi, e := os.Stat(path)
		if e != nil {
			fmt.Fprintln(stderr, e)
			return 1
		}
		fmt.Fprintf(stdout, "%s already exists (modified %s)\n", path, fi.ModTime().Format("2006-01-02 15:04:05"))
		return 0
	}
	fmt.Fprintln(stdout, path)
	return 0
}

func writeConfigTemplate(path string) (bool, error) {
	body, err := config.Template()
	if err != nil {
		return false, err
	}
	err = atomicfile.Create(path, []byte(body), 0o600)
	if os.IsExist(err) {
		return false, nil
	}
	return err == nil, err
}

func cmdConfig(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, configUsage)
		return 2
	}
	switch args[0] {
	case "path":
		fmt.Fprintln(stdout, configPath())
		return 0
	case "show":
		return configShow(stdout, stderr)
	case "edit":
		return configEdit(stdout, stderr)
	case "check":
		return configCheck(stdout, stderr)
	case "apply":
		return configApply(stdout, stderr)
	default:
		fmt.Fprintln(stderr, configUsage)
		return 2
	}
}

// staticConfigProblems are the global-config errors found without Docker:
// [proxy] rendering and required auxiliary files.
func staticConfigProblems(cfg config.Config) []string {
	var problems []string
	if cfg.Proxy != nil {
		if _, err := proxy.Render(*cfg.Proxy); err != nil {
			problems = append(problems, fmt.Sprintf("%s: [proxy]: %v", configPath(), err))
		}
	}
	for _, f := range cfg.Session.Files {
		// A repeat of a per-CLI built-in is still delivered elsewhere.
		if builtin, duplicate, _ := f.BuiltinDuplicate(); (duplicate && builtin.CLI == "") || f.Optional {
			continue
		}
		host, err := auxfiles.ExpandHome(f.Host)
		if err == nil {
			var fi os.FileInfo
			fi, err = os.Stat(host)
			if err == nil && !fi.Mode().IsRegular() {
				err = fmt.Errorf("not a regular file")
			}
			if err == nil {
				var in *os.File
				in, err = os.Open(host)
				if err == nil {
					in.Close()
				}
			}
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("required auxiliary file %s: %v", f.Host, err))
		}
	}
	return problems
}

// configCheck validates only the global config. With [proxy] it also renders
// the sidecar configuration and runs `mihomo -t` (formerly `proxy check`);
// on a platform without proxy support those runtime checks are skipped with a
// warning, since `grant check` reports the platform for grants that need it.
func configCheck(stdout, stderr io.Writer) int {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: config error: %v\n", err)
		return 95
	}
	if problems := staticConfigProblems(cfg); len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintf(stderr, "Agentbox: config error: %s\n", p)
		}
		return 95
	}
	if cfg.Proxy != nil {
		if code := proxyRuntimeCheck(stderr); code != 0 {
			return code
		}
	}
	for _, list := range cfg.ListResults() {
		for _, note := range list.Info {
			fmt.Fprintf(stdout, "[info] %s: %s\n", list.Name, note)
		}
	}
	for i, f := range cfg.Session.Files {
		if builtin, duplicate, _ := f.BuiltinDuplicate(); duplicate {
			fmt.Fprintf(stdout, "[info] session.files[%d] guest %q %s\n", i, f.Guest, config.DuplicateNote(builtin))
		}
	}
	fmt.Fprintln(stdout, "config valid")
	return 0
}

func proxyRuntimeCheck(stderr io.Writer) int {
	skip := proxySupport()
	if skip == nil {
		skip = proxyPlatform()
	}
	if skip != nil {
		fmt.Fprintf(stderr, "agentbox: warning: proxy runtime checks (mihomo -t) skipped: %v\n", skip)
		return 0
	}
	if err := proxyCheck(); err != nil {
		fmt.Fprintf(stderr, "Agentbox: config check: [proxy]: %v\n", err)
		var configErr *container.ProxyConfigError
		if errors.As(err, &configErr) {
			return 95
		}
		return 92
	}
	return 0
}

// configApply makes [proxy] take effect by rendering the configuration and
// restarting the sidecar (formerly `proxy restart`). Other settings apply on
// the next invocation.
func configApply(stdout, stderr io.Writer) int {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: config error: %v\nhint: run `agentbox config check`\n", err)
		return 95
	}
	if cfg.Proxy == nil {
		fmt.Fprintln(stdout, "no [proxy] configured; other settings apply on the next invocation")
		return 0
	}
	if err := proxySupport(); err != nil {
		fmt.Fprintln(stderr, "Agentbox:", err)
		return 95
	}
	if err := proxyRestart(); err != nil {
		fmt.Fprintln(stderr, "Agentbox:", err)
		var configErr *container.ProxyConfigError
		if errors.As(err, &configErr) {
			return 95
		}
		return 92
	}
	fmt.Fprintln(stdout, "proxy configuration applied")
	return 0
}

// configEdit writes the template when the file is missing, opens the
// editor, checks the result and offers to apply a changed [proxy].
func configEdit(stdout, stderr io.Writer) int {
	if !requireTerminal("agentbox config path", stderr) {
		return 2
	}
	path := configPath()
	if _, err := writeConfigTemplate(path); err != nil {
		fmt.Fprintf(stderr, "Agentbox: %v\n", err)
		return 1
	}
	old, oldErr := config.Load()
	before, after, code := editFile(path, stderr)
	if code != 0 {
		return code
	}
	if bytes.Equal(before, after) {
		fmt.Fprintln(stdout, "no changes")
		return 0
	}
	if code := configCheck(stdout, stderr); code != 0 {
		return code
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: config error: %v\n", err)
		return 95
	}
	if oldErr != nil || old.Image.Ref() != cfg.Image.Ref() {
		fmt.Fprintln(stderr, "agentbox: [image] changed; run `agentbox upgrade --all` to move workspaces to it")
	}
	if oldErr == nil && old.GPUInject() != cfg.GPUInject() {
		fmt.Fprintln(stderr, "agentbox: [gpu] inject changed; GPU workspaces keep the old injection until `agentbox grant apply` in each of them")
	}
	proxyChanged := oldErr != nil || !reflect.DeepEqual(old.Proxy, cfg.Proxy)
	switch {
	case !proxyChanged:
	case cfg.Proxy == nil:
		fmt.Fprintln(stderr, "agentbox: [proxy] removed; a running sidecar keeps its configuration until `agentbox proxy stop`")
	case confirmVerb("[proxy] changed. Apply now?", stderr):
		return configApply(stdout, stderr)
	default:
		fmt.Fprintln(stderr, "agentbox: run `agentbox config apply` to apply [proxy]")
	}
	return 0
}

// configShow prints the effective configuration with the source of each
// value. No setting reads an environment variable; only the file location
// follows XDG_CONFIG_HOME, which the header names.
func configShow(stdout, stderr io.Writer) int {
	path := configPath()
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: config error: %v\nhint: run `agentbox config check`\n", err)
		return 95
	}
	header := "# file: " + path
	if os.Getenv("XDG_CONFIG_HOME") != "" {
		header += " (location from XDG_CONFIG_HOME)"
	}
	if _, err := os.Stat(path); err != nil {
		header += " (absent; built-in defaults)"
	}
	fmt.Fprintln(stdout, header)
	fmt.Fprintln(stdout, "# scalar values are marked default or file; lists show each entry source")
	proxyNote := ""
	if cfg.Proxy != nil {
		p := cfg.Proxy.Redacted()
		cfg.Proxy = &p
		if ok, err := proxyApplied(); err != nil {
			proxyNote = fmt.Sprintf(" # applied: unknown (%v)", err)
		} else {
			proxyNote = " # applied: " + yesNo(ok)
		}
	}
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(cfg); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var md toml.MetaData
	var arraySources struct {
		Session struct {
			Files []map[string]any `toml:"files"`
		} `toml:"session"`
	}
	if data, err := os.ReadFile(path); err == nil {
		md, _ = toml.Decode(string(data), &struct{}{})
		_, _ = toml.Decode(string(data), &arraySources)
	}
	listSources := make(map[string]string)
	for _, list := range cfg.ListResults() {
		var sources []string
		for _, entry := range list.Entries {
			note := fmt.Sprintf("%q (%s)", entry.Value, entry.Source)
			if entry.DeniedBy != "" {
				note += ", denied (" + entry.DeniedBy + ")"
			}
			sources = append(sources, note)
		}
		listSources[list.Name] = strings.Join(sources, ", ")
	}
	section := []string{}
	fileIndex := -1
	for _, line := range strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			section = strings.Split(strings.Trim(trimmed, "[]"), ".")
			if trimmed == "[[session.files]]" {
				fileIndex++
			}
			if trimmed == "[proxy]" {
				line += proxyNote
			}
			fmt.Fprintln(stdout, line)
			continue
		}
		if trimmed == "" {
			fmt.Fprintln(stdout)
			continue
		}
		source := "default"
		key := strings.TrimSpace(strings.SplitN(line, "=", 2)[0])
		arrayKeyPresent := false
		if len(section) == 2 && section[0] == "session" && section[1] == "files" && fileIndex >= 0 && fileIndex < len(arraySources.Session.Files) {
			_, arrayKeyPresent = arraySources.Session.Files[fileIndex][key]
		}
		if md.IsDefined(append(append([]string{}, section...), key)...) || arrayKeyPresent {
			source = "file"
		}
		if list, ok := listSources[strings.Join(append(append([]string{}, section...), key), ".")]; ok {
			source = list
		}
		fmt.Fprintf(stdout, "%s # %s\n", line, source)
	}
	return 0
}

func yesNo(ok bool) string {
	if ok {
		return "yes"
	}
	return "no"
}
