package cli

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/KeithCoreDumped/agentbox/internal/atomicfile"
	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
	"github.com/KeithCoreDumped/agentbox/internal/config"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/proxy"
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
