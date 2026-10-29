//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/linkagent"
)

// uv option classes for `uv python install|upgrade` (uv 0.9 CLI).
const (
	optOutput  = iota // output only: accepted, not forwarded
	optProject        // --directory/--project: only locate a version file
	optHelp           // help or version: container uv runs unchanged
	optWrite          // changes what host uv writes or replaces
	optSource         // changes the download source, network or TLS
	optConfig         // changes host uv configuration, cache or behavior
)

type uvOption struct {
	class int
	value bool // takes a value
}

// uvLongOptions are uv's global options plus those of `python install` and
// `python upgrade`. Value-taking options are needed to locate the subcommand.
var uvLongOptions = map[string]uvOption{
	"quiet": {optOutput, false}, "verbose": {optOutput, false}, "no-progress": {optOutput, false},
	"color": {optOutput, true}, "no-color": {optOutput, false},
	"directory": {optProject, true}, "project": {optProject, true},
	"help": {optHelp, false}, "version": {optHelp, false},
	"force": {optWrite, false}, "default": {optWrite, false}, "reinstall": {optWrite, false},
	"upgrade": {optWrite, false}, "install-dir": {optWrite, true}, "no-bin": {optWrite, false},
	"no-registry": {optWrite, false}, "compile-bytecode": {optWrite, false},
	"mirror": {optSource, true}, "pypy-mirror": {optSource, true}, "python-downloads-json-url": {optSource, true},
	"native-tls": {optSource, false}, "no-native-tls": {optSource, false}, "allow-insecure-host": {optSource, true},
	"offline": {optSource, false}, "no-offline": {optSource, false},
	"cache-dir": {optConfig, true}, "no-cache": {optConfig, false}, "config-file": {optConfig, true},
	"no-config": {optConfig, false}, "managed-python": {optConfig, false}, "no-managed-python": {optConfig, false},
	"no-python-downloads": {optConfig, false}, "allow-python-downloads": {optConfig, false},
	"python-preference": {optConfig, true}, "python-fetch": {optConfig, true}, "preview": {optConfig, false},
	"no-preview": {optConfig, false}, "preview-features": {optConfig, true}, "isolated": {optConfig, false},
	"show-settings": {optConfig, false},
}

var uvShortOptions = map[byte]string{'q': "quiet", 'v': "verbose", 'h': "help", 'V': "version",
	'f': "force", 'r': "reinstall", 'U': "upgrade", 'i': "install-dir", 'n': "no-cache"}

// uvCommands are uv's top-level subcommands, used only when an unknown option
// leaves the subcommand position ambiguous.
var uvCommands = map[string]bool{"auth": true, "run": true, "init": true, "add": true, "remove": true,
	"version": true, "sync": true, "lock": true, "export": true, "tree": true, "format": true, "tool": true,
	"python": true, "pip": true, "venv": true, "build": true, "publish": true, "cache": true, "self": true, "help": true}

var optionReasons = map[int]string{
	optWrite:  "it changes what host uv writes or replaces in host directories used by host venvs",
	optSource: "it changes the download source or network behavior; the host install uses the host's own uv configuration and proxy",
	optConfig: "it changes host uv configuration, cache or behavior",
}

type uvArgs struct {
	words             []string
	directory         string
	project           string
	help              bool
	refused, unknown  string // first refused or unrecognized option
	refusedClass      int
	unknownBeforeWord bool // an unknown option precedes the first positional word
}

func (a *uvArgs) note(name string, o uvOption, ok bool, display string) {
	switch {
	case !ok:
		if a.unknown == "" {
			a.unknown = display
		}
		if len(a.words) == 0 {
			a.unknownBeforeWord = true
		}
	case o.class == optHelp:
		a.help = true
	case o.class >= optWrite && a.refused == "":
		a.refused, a.refusedClass = display, o.class
	}
}

// parseUVArgs splits argv into positional words and classified options. Known
// value-taking options consume their value; unknown options consume nothing.
func parseUVArgs(args []string) uvArgs {
	var a uvArgs
	for i := 0; i < len(args); i++ {
		s := args[i]
		switch {
		case s == "--":
			a.words = append(a.words, args[i+1:]...)
			return a
		case strings.HasPrefix(s, "--"):
			name, value, inline := strings.Cut(s[2:], "=")
			o, ok := uvLongOptions[name]
			if ok && inline && !o.value {
				ok = false // uv rejects a value for a flag
			}
			if ok && o.value && !inline {
				if i+1 < len(args) {
					i++
					value = args[i]
				} else {
					ok = false // uv rejects a missing value
				}
			}
			if ok && name == "directory" {
				a.directory = value
			}
			if ok && name == "project" {
				a.project = value
			}
			a.note(name, o, ok, "--"+name)
		case len(s) > 1 && s[0] == '-':
			// A cluster such as -qq or -vv; a value-taking letter ends it.
			for j := 1; j < len(s); j++ {
				name, known := uvShortOptions[s[j]]
				o := uvLongOptions[name]
				a.note(name, o, known, "-"+string(s[j]))
				if known && o.value {
					if j == len(s)-1 && i+1 < len(args) {
						i++
					}
					break
				}
			}
		default:
			a.words = append(a.words, s)
		}
	}
	return a
}

// pythonCommand recognizes `uv python install|upgrade|uninstall` in a uv = true
// container wherever uv's options appear. install and upgrade become a
// structured request for the host link agent: output options are accepted but
// not forwarded, --directory/--project only locate a version file, and options
// that change what or where host uv writes, its sources or its configuration are
// refused, as is any option not recognized. uninstall is always refused. Help
// and every other command run container uv unchanged. from names the version
// file the versions were read from, if any.
func pythonCommand(args []string) (q linkagent.PythonRequest, from string, handled bool, err error) {
	a := parseUVArgs(args)
	w := a.words
	isOp := func(w []string) bool {
		return len(w) >= 2 && w[0] == "python" && (w[1] == "install" || w[1] == "upgrade" || w[1] == "uninstall")
	}
	switch {
	case isOp(w):
	case a.unknownBeforeWord && len(w) >= 1 && !uvCommands[w[0]] && isOp(w[1:]):
		// The unknown option may have taken w[0] as its value.
		w = w[1:]
	default:
		return q, "", false, nil
	}
	op := w[1]
	if a.help {
		return q, "", false, nil
	}
	if op == "uninstall" {
		return q, "", true, errors.New("`uv python uninstall` is refused in the container: interpreters belong to the host and host venvs may use them; run it on the host")
	}
	if a.refused != "" {
		return q, "", true, fmt.Errorf("`uv python %s` runs on the host and refuses %s: %s; run the command on the host if you need it", op, a.refused, optionReasons[a.refusedClass])
	}
	if a.unknown != "" {
		return q, "", true, fmt.Errorf("`uv python %s` runs on the host and refuses unrecognized option %s; run `uv python %s <version>...`, or run the command on the host", op, a.unknown, op)
	}
	q = linkagent.PythonRequest{Op: op, Versions: w[2:]}
	if len(q.Versions) == 0 {
		if op == "upgrade" {
			return q, "", true, errors.New("`uv python upgrade` without versions would upgrade every host interpreter; list them, for example `uv python upgrade 3.12`")
		}
		if q.Versions, from, err = defaultPythonVersions(a.directory, a.project); err != nil {
			return q, from, true, err
		}
	}
	if err = linkagent.ValidatePythonRequest(q); err != nil && from != "" {
		err = fmt.Errorf("%s: %w", from, err)
	}
	return q, from, true, err
}

// defaultPythonVersions resolves `uv python install` without targets in the
// container the way uv does, so the host never reads its own cwd: UV_PYTHON,
// else the nearest .python-versions or .python-version from the project
// directory up to /, else the user-level file in uv's configuration directory.
// Without any, uv would install the latest Python; that is refused.
func defaultPythonVersions(directory, project string) ([]string, string, error) {
	if v := os.Getenv("UV_PYTHON"); v != "" {
		return []string{v}, "UV_PYTHON", nil
	}
	if directory == "" {
		directory = os.Getenv("UV_WORKING_DIR")
	}
	if project == "" {
		project = os.Getenv("UV_PROJECT")
	}
	dir, err := os.Getwd()
	if err != nil {
		return nil, "", err
	}
	for _, d := range []string{directory, project} {
		if d != "" {
			if !filepath.IsAbs(d) {
				d = filepath.Join(dir, d)
			}
			dir = filepath.Clean(d)
		}
	}
	for d := dir; ; d = filepath.Dir(d) {
		if v, f, ok, err := readVersionFile(d); ok || err != nil {
			return v, f, err
		}
		if d == filepath.Dir(d) {
			break
		}
	}
	if !envTrue(os.Getenv("UV_NO_CONFIG")) {
		cfg := os.Getenv("XDG_CONFIG_HOME")
		if cfg == "" || !filepath.IsAbs(cfg) {
			if home := os.Getenv("HOME"); home != "" {
				cfg = filepath.Join(home, ".config")
			}
		}
		if cfg != "" {
			if v, f, ok, err := readVersionFile(filepath.Join(cfg, "uv")); ok || err != nil {
				return v, f, err
			}
		}
	}
	return nil, "", fmt.Errorf("`uv python install` without versions found no UV_PYTHON, .python-versions or .python-version from %s upward; host uv would install the latest Python, so name the version, for example `uv python install 3.12`", dir)
}

func envTrue(v string) bool {
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// readVersionFile reads .python-versions, else .python-version, in dir. Lines
// are trimmed; empty lines and lines starting with # are skipped.
func readVersionFile(dir string) ([]string, string, bool, error) {
	for _, name := range []string{".python-versions", ".python-version"} {
		p := filepath.Join(dir, name)
		fi, err := os.Stat(p)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		f, err := os.Open(p)
		if err != nil {
			return nil, p, true, err
		}
		b, err := io.ReadAll(io.LimitReader(f, 64<<10))
		f.Close()
		if err != nil {
			return nil, p, true, err
		}
		var versions []string
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line != "" && !strings.HasPrefix(line, "#") {
				versions = append(versions, line)
			}
		}
		if len(versions) == 0 {
			return nil, p, true, fmt.Errorf("%s lists no Python version; name the version, for example `uv python install 3.12`", p)
		}
		return versions, p, true, nil
	}
	return nil, "", false, nil
}
