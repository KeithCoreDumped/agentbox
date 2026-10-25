//go:build darwin || linux

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/version"
	"golang.org/x/term"
)

const guestToolRoot = "/opt/agentbox/tools/"

// updateHint only consumes update-check caches the CLIs keep in the
// workspace HOME; it never checks a network endpoint or changes CLI update
// settings. Piped sessions stay silent.
func updateHint(argv []string) {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return
	}
	if message := hintMessage(argv, os.Getenv("HOME")); message != "" {
		fmt.Fprintln(os.Stderr, "agentbox: "+message)
	}
}

func hintMessage(argv []string, home string) string {
	if len(argv) == 0 || !strings.HasPrefix(argv[0], guestToolRoot) {
		return ""
	}
	p := strings.Split(strings.TrimPrefix(argv[0], guestToolRoot), "/")
	if len(p) < 2 {
		return ""
	}
	// Version directories are <version>-<identity>; the identity is hex, so
	// the last separator keeps prerelease versions intact.
	i := strings.LastIndex(p[1], "-")
	if i <= 0 {
		return ""
	}
	host := p[1][:i]
	var cache string
	switch p[0] {
	case "codex":
		cache = filepath.Join(home, ".codex", "version.json")
	case "grok":
		cache = filepath.Join(home, ".grok", "version.json")
	default:
		return ""
	}
	f, err := os.Open(cache)
	if err != nil {
		return ""
	}
	defer f.Close()
	var v struct {
		Latest  string `json:"latest_version"`
		Version string `json:"version"`
		Stable  string `json:"stable_version"`
	}
	if json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&v) != nil {
		return ""
	}
	latest := v.Latest
	if p[0] == "grok" {
		latest = v.Stable
		if latest == "" {
			latest = v.Version
		}
	}
	latest = version.Extract(latest)
	if latest == "" || version.Compare(latest, host) <= 0 {
		return ""
	}
	return fmt.Sprintf("%s %s available (host %s); update the host CLI", p[0], latest, host)
}
