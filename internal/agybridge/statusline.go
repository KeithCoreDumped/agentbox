package agybridge

import (
	"path/filepath"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/auxfiles"
)

// StatusLine holds a projection decision until the script snapshot is ready.
type StatusLine struct {
	command string
	warning string
}

func PlanStatusLine(projection map[string]any, home string) StatusLine {
	line, _ := projection["statusLine"].(map[string]any)
	command, ok := line["command"].(string)
	if !ok {
		return StatusLine{}
	}
	words, parsed := shellWords(command)
	var args []string
	matched := true
	switch {
	case !parsed || home == "":
		matched = false
	case len(words) >= 2 && filepath.Base(words[0]) == "node" &&
		filepath.Clean(words[1]) == filepath.Join(home, auxfiles.PowerlineScript):
		args = words[2:]
	case len(words) >= 1 && filepath.Clean(words[0]) == filepath.Join(home, auxfiles.PowerlineLauncher):
		// agy-powerline 3.x launcher; it only picks a Node and execs the script.
		args = words[1:]
	default:
		matched = false
	}
	if matched {
		quoted := []string{"node", shellQuote(filepath.Join(home, auxfiles.PowerlineScript))}
		for _, word := range args {
			quoted = append(quoted, shellQuote(word))
		}
		return StatusLine{command: strings.Join(quoted, " ")}
	}
	if fields := strings.Fields(command); len(fields) > 0 && strings.ContainsAny(fields[0], "/~$") {
		return StatusLine{warning: "statusLine dropped: command uses a host path"}
	}
	return StatusLine{}
}

// Apply completes the decision and returns its diagnostic and any warning.
func (s StatusLine) Apply(projection map[string]any, scriptReady bool) (description, warning string) {
	if s.command != "" && !scriptReady {
		s.warning = "statusLine dropped: agy-powerline script unavailable for delivery"
	}
	if s.warning != "" {
		delete(projection, "statusLine")
		return "", s.warning
	}
	if s.command != "" {
		projection["statusLine"].(map[string]any)["command"] = s.command
		return "statusLine will be rewritten for agy-powerline", ""
	}
	if _, ok := projection["statusLine"]; !ok {
		return "host has no statusLine setting", ""
	}
	return "statusLine will be projected unchanged", ""
}

func shellQuote(word string) string {
	return "'" + strings.ReplaceAll(word, "'", "'\"'\"'") + "'"
}

// shellWords accepts shell quoting without escapes, substitutions or operators.
// An unquoted newline separates commands, so it is rejected like ';'.
func shellWords(command string) ([]string, bool) {
	var words []string
	var word strings.Builder
	var quote byte
	started := false
	for i := 0; i < len(command); i++ {
		ch := command[i]
		if ch == 0 {
			return nil, false
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			} else if quote == '"' && strings.ContainsRune("$`\\", rune(ch)) {
				return nil, false
			} else {
				word.WriteByte(ch)
			}
			continue
		}
		switch ch {
		case ' ', '\t':
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		case '\'', '"':
			started = true
			quote = ch
		case '\n', '\\', '$', '`', '|', '&', ';', '<', '>', '(', ')', '*', '?', '[', ']', '#', '~':
			return nil, false
		default:
			started = true
			word.WriteByte(ch)
		}
	}
	if quote != 0 {
		return nil, false
	}
	if started {
		words = append(words, word.String())
	}
	return words, true
}
