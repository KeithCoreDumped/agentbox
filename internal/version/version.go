// Package version extracts and compares CLI version strings for the
// image-vs-host version constraint of design 01 §8: the managed image's
// CLI must never be newer than the host CLI, or AionCore's probe would
// make it pass flags the host CLI does not support.
package version

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// readTimeout bounds a `<cli> --version` probe. Real CLIs answer in
// milliseconds; the cap keeps doctor/session paths from hanging on a
// broken install.
const readTimeout = 10 * time.Second

// Extract returns the first dotted-numeric token in --version output —
// "2.0.5" from "2.0.5 (Claude Code)" or "codex-cli 0.42.0". Returns ""
// when no token has a numeric major component.
func Extract(s string) string {
	for _, tok := range strings.Fields(s) {
		tok = strings.Trim(tok, "()[]{},;v")
		if isDottedNumeric(tok) {
			return tok
		}
	}
	return ""
}

func isDottedNumeric(tok string) bool {
	if tok == "" {
		return false
	}
	for _, part := range strings.Split(tok, ".") {
		if part == "" {
			return false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

// Compare orders two dotted-numeric versions: -1, 0, +1. Missing
// components count as 0, so "2.0" equals "2.0.0". Components that are
// not plain integers (pre-release tags like "2.0.0-rc1") compare by
// their numeric prefix, falling back to 0 — adequate for the released
// CLI versions this check guards.
func Compare(a, b string) int {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		ai, bi := 0, 0
		if i < len(as) {
			ai = numericPrefix(as[i])
		}
		if i < len(bs) {
			bi = numericPrefix(bs[i])
		}
		if ai != bi {
			if ai < bi {
				return -1
			}
			return 1
		}
	}
	return 0
}

func numericPrefix(s string) int {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	n, _ := strconv.Atoi(s[:i])
	return n
}

// Read runs `bin --version` with a bounded timeout and extracts the
// version token from its stdout.
func Read(bin string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), readTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").Output()
	if err != nil {
		return "", err
	}
	v := Extract(string(out))
	if v == "" {
		line := strings.TrimSpace(string(out))
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			line = line[:i]
		}
		return "", fmt.Errorf("no version token in %q", line)
	}
	return v, nil
}
