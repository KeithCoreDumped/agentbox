package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/container"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// initConfig writes the commented template once; an existing file is kept.
func initConfig(path string, stdout, stderr io.Writer) int {
	body, err := config.Template()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	err = atomicfile.Create(path, []byte(body), 0o600)
	if os.IsExist(err) {
		fi, e := os.Stat(path)
		if e == nil {
			fmt.Fprintf(stdout, "%s already exists (modified %s)\n", path, fi.ModTime().Format("2006-01-02 15:04:05"))
			return 0
		}
		fmt.Fprintln(stderr, e)
		return 1
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, path)
	return 0
}

// checkManagedGrants validates the grant of every managed workspace the way
// create does. Docker is only consulted for the recorded conda prefix and the
// proxy platform; when it is unavailable the platform check is a warning.
func checkManagedGrants(stderr io.Writer) bool {
	entries, err := workspace.Entries()
	if err != nil {
		fmt.Fprintf(stderr, "Agentbox: workspace registry: %v\n", err)
		return false
	}
	roots := make([]string, 0, len(entries))
	for root := range entries {
		roots = append(roots, root)
	}
	sort.Strings(roots)
	ok := true
	for _, root := range roots {
		profile := entries[root].Profile
		if profile == "" {
			profile = workspace.DefaultProfile
		}
		c, _ := container.Find(workspace.ID(root, profile))
		g, err := grants.LoadWithConda(root, profile, container.RecordedCondaPrefix(c))
		if err == nil {
			err = container.CheckGrantRequirements(g)
			var proxyErr *container.ProxyConfigError
			if err != nil && !errors.As(err, &proxyErr) {
				fmt.Fprintf(stderr, "workspace %s (profile %s): grant warning: cannot check proxy platform: %v\n", root, profile, err)
				continue
			}
		}
		if err != nil {
			fmt.Fprintf(stderr, "workspace %s (profile %s): grant error: %v\n", root, profile, err)
			ok = false
		}
	}
	return ok
}

func cmdConfig(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		fmt.Fprintln(stderr, "usage: agentbox config init|path|show|check")
		return 2
	}
	path := filepath.Join(paths.ConfigDir(), "config.toml")
	switch args[0] {
	case "path":
		fmt.Fprintln(stdout, path)
		return 0
	case "init":
		return initConfig(path, stdout, stderr)
	case "check":
		cfg, err := config.Load()
		if err != nil {
			fmt.Fprintf(stderr, "Agentbox: config error: %v\n", err)
			return 95
		}
		if cfg.Proxy != nil {
			if _, err := proxy.Render(*cfg.Proxy); err != nil {
				fmt.Fprintf(stderr, "Agentbox: config error: %v\n", err)
				return 95
			}
		}
		bad := false
		for _, f := range cfg.Session.Files {
			if f.Optional {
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
				fmt.Fprintf(stderr, "required auxiliary file %s: %v\n", f.Host, err)
				bad = true
			}
		}
		if !checkManagedGrants(stderr) {
			bad = true
		}
		if bad {
			return 95
		}
		fmt.Fprintln(stdout, "config valid")
		return 0
	case "show":
		cfg, err := config.Load()
		if err != nil {
			fmt.Fprintf(stderr, "Agentbox: config error: %v\n", err)
			return 95
		}
		if cfg.Proxy != nil {
			p := cfg.Proxy.Redacted()
			cfg.Proxy = &p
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
		section := []string{}
		fileIndex := -1
		for _, line := range strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "[") {
				section = strings.Split(strings.Trim(trimmed, "[]"), ".")
				if trimmed == "[[session.files]]" {
					fileIndex++
				}
				fmt.Fprintln(stdout, line)
				continue
			}
			if strings.TrimSpace(line) == "" {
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
			fmt.Fprintf(stdout, "%s # %s\n", line, source)
		}
		return 0
	default:
		fmt.Fprintln(stderr, "usage: agentbox config init|path|show|check")
		return 2
	}
}
