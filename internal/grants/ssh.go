package grants

import (
	"fmt"
	"regexp"
	"strings"
)

// SSHGrant is one [[ssh]] entry: the container may open the SSH bridge
// named Name, which the host turns into `ssh -- Host` running the remote
// `agentbox ssh-proxy Workspace` (docs/plans/261216-ssh-bridge.md §3).
//
// Like Permission it is runtime authorization: read when a bridge opens,
// never part of the digest, never a reason to replace the container.
type SSHGrant struct {
	// Name is what the container sends; also the ssh host name inside it.
	Name string
	// Host is a host ~/.ssh/config alias or host name, passed after `--`.
	Host string
	// Workspace is the remote canonical path or `agentbox list` ID.
	Workspace string
	// Agentbox is the remote agentbox path ("" = discover). Absolute or
	// starting with "~/".
	Agentbox string
}

type sshTOML struct {
	Name      string `toml:"name"`
	Host      string `toml:"host"`
	Workspace string `toml:"workspace"`
	Agentbox  string `toml:"agentbox"`
}

var (
	sshNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)
	// sshWordRE limits workspace and agentbox to characters that need no
	// interpretation by any remote login shell once single-quoted. Quotes,
	// whitespace, '$', '`', '!', '\\', ';', '&', '|', '<', '>', '*', '?',
	// '(', ')', '{', '}', '[', ']', '#' and control characters are excluded.
	sshWordRE = regexp.MustCompile(`^[A-Za-z0-9._/~+@:=-]+$`)
)

const maxSSHField = 1024

// validateSSH checks the [[ssh]] entries without touching the host.
func validateSSH(entries []sshTOML) ([]SSHGrant, error) {
	var out []SSHGrant
	seen := map[string]bool{}
	for i, e := range entries {
		where := fmt.Sprintf("[[ssh]] #%d", i+1)
		if e.Name != "" {
			where = fmt.Sprintf("[[ssh]] %q", e.Name)
		}
		if !sshNameRE.MatchString(e.Name) {
			return nil, fmt.Errorf("%s: name must be 1-63 characters of a-z, 0-9, '.' and '-', starting with a letter or digit", where)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("[[ssh]] name %q is listed more than once", e.Name)
		}
		seen[e.Name] = true
		if err := checkSSHHost(e.Host); err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		if err := checkSSHWord("workspace", e.Workspace); err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		if e.Agentbox != "" {
			if err := checkSSHWord("agentbox", e.Agentbox); err != nil {
				return nil, fmt.Errorf("%s: %w", where, err)
			}
			if !strings.HasPrefix(e.Agentbox, "/") && !strings.HasPrefix(e.Agentbox, "~/") {
				return nil, fmt.Errorf("%s: agentbox must be an absolute path or start with ~/", where)
			}
		}
		out = append(out, SSHGrant(e))
	}
	return out, nil
}

func checkSSHHost(h string) error {
	switch {
	case h == "":
		return fmt.Errorf("host is empty")
	case len(h) > maxSSHField:
		return fmt.Errorf("host is too long")
	case strings.HasPrefix(h, "-"):
		return fmt.Errorf("host must not start with '-'")
	}
	for _, r := range h {
		if r <= ' ' || r == 0x7f || r > 0x7e {
			return fmt.Errorf("host must not contain whitespace, control or non-ASCII characters")
		}
	}
	return nil
}

func checkSSHWord(key, v string) error {
	switch {
	case v == "":
		return fmt.Errorf("%s is empty", key)
	case len(v) > maxSSHField:
		return fmt.Errorf("%s is too long", key)
	case strings.HasPrefix(v, "-"):
		return fmt.Errorf("%s must not start with '-'", key)
	case !sshWordRE.MatchString(v):
		return fmt.Errorf("%s may only contain letters, digits and . _ / ~ + @ : = -", key)
	}
	return nil
}

// LoadSSH reads the [[ssh]] entries for (canonical, profile) without
// validating mounts, devices or other host-derived resources, so the
// bridge can re-check authorization on every open. A missing file yields
// no entries. Decode errors (TOML, unknown keys, workspace mismatch, any
// invalid [[ssh]] entry) are returned as *FileError.
func LoadSSH(canonical, profile string) ([]SSHGrant, error) {
	f, err := loadDecoded(canonical, profile)
	return f.ssh, err
}

// FindSSH returns the entry named name, or false.
func FindSSH(entries []SSHGrant, name string) (SSHGrant, bool) {
	for _, e := range entries {
		if e.Name == name {
			return e, true
		}
	}
	return SSHGrant{}, false
}
