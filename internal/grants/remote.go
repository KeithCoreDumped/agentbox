package grants

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/sshbridge"
)

// RemoteGrant is one [[remote]] entry: the container may open the bridge
// named Name, which the host routes to a workspace, a Docker container or
// a host shell, on this host or on Host (docs/plans/261221-remote.md §2).
//
// Like Permission it is runtime authorization: read when a bridge opens,
// never part of the digest, never a reason to replace the container.
//
// Password is a secret: String and GoString hide it, and it must never
// reach argv, the environment, logs or command output.
type RemoteGrant struct {
	// Name is what the container sends; also the ssh host name inside it.
	Name string
	// Host is an ssh_config alias, a host name or [user@]host[:port];
	// "" is this host.
	Host string
	// Target is a workspace path ("/..." or "~/..."), an `agentbox list`
	// workspace ID, or a Docker container name or ID; "" with a Host is
	// the host's shell.
	Target string
	// User is the user for a non-workspace container target.
	User string
	// Password and Identity authenticate the ssh master to Host; at most
	// one is set, and only with Host.
	Password string
	Identity string
	// Agentbox is the remote agentbox path ("" = discover). Absolute or
	// starting with "~/"; only with Host and Target.
	Agentbox string
}

// String hides the password.
func (g RemoteGrant) String() string {
	pw := ""
	if g.Password != "" {
		pw = " password=<hidden>"
	}
	return fmt.Sprintf("[[remote]] %s host=%q target=%q user=%q identity=%q agentbox=%q%s", g.Name, g.Host, g.Target, g.User, g.Identity, g.Agentbox, pw)
}

// GoString hides the password from %#v.
func (g RemoteGrant) GoString() string { return g.String() }

// Dest parses Host for ssh; only valid when Host is set.
func (g RemoteGrant) Dest() (sshbridge.Dest, error) { return sshbridge.ParseDest(g.Host) }

// Auth is the ssh master authentication of the entry.
func (g RemoteGrant) Auth() sshbridge.Auth {
	return sshbridge.Auth{Password: g.Password, Identity: g.Identity}
}

// Route names how the host reaches the target: "local" (no Host),
// "ssh" (Host and Target) or "host-shell" (Host without Target).
func (g RemoteGrant) Route() string {
	switch {
	case g.Host == "":
		return RouteLocal
	case g.Target == "":
		return RouteHostShell
	}
	return RouteSSH
}

// Routes of a [[remote]] entry.
const (
	RouteLocal     = "local"
	RouteSSH       = "ssh"
	RouteHostShell = "host-shell"
)

type remoteTOML struct {
	Name     string `toml:"name"`
	Host     string `toml:"host"`
	Target   string `toml:"target"`
	User     string `toml:"user"`
	Password string `toml:"password"`
	Identity string `toml:"identity"`
	Agentbox string `toml:"agentbox"`
}

var (
	remoteNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,62}$`)
	// remoteWordRE limits paths to characters that need no interpretation
	// by any remote login shell once single-quoted. Quotes, whitespace,
	// '$', '`', '!', '\\', ';', '&', '|', '<', '>', '*', '?', '(', ')',
	// '{', '}', '[', ']', '#' and control characters are excluded.
	remoteWordRE = regexp.MustCompile(`^[A-Za-z0-9._/~+@:=-]+$`)
	// containerTokenRE is a Docker container name or ID.
	containerTokenRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	// remoteUserRE is user[:group], by name or number.
	remoteUserRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*(:[A-Za-z0-9_][A-Za-z0-9_.-]*)?$`)
)

const maxRemoteField = 1024

// ErrSSHRenamed is the decode error for the pre-release [[ssh]] table.
var ErrSSHRenamed = errors.New("[[ssh]] was renamed to [[remote]] and workspace to target; rename them in the grant (agentbox grant edit)")

// ValidTarget checks a target value: a workspace path ("/..." or "~/..."
// in the shell-safe charset) or a workspace ID, container name or
// container ID ([A-Za-z0-9][A-Za-z0-9_.-]*, at most 128 bytes).
func ValidTarget(t string) error {
	switch {
	case t == "":
		return errors.New("target is empty")
	case len(t) > maxRemoteField:
		return errors.New("target is too long")
	case strings.HasPrefix(t, "/") || strings.HasPrefix(t, "~/"):
		if !remoteWordRE.MatchString(t) {
			return errors.New("target path may only contain letters, digits and . _ / ~ + @ : = -")
		}
		return nil
	case strings.HasPrefix(t, "~"):
		return errors.New("target path must be absolute or start with ~/")
	case len(t) > 128 || !containerTokenRE.MatchString(t):
		return errors.New("target must be a workspace path (/... or ~/...), a workspace ID, or a container name or ID (letters, digits, _ . -, starting with a letter or digit)")
	}
	return nil
}

// ValidUser checks a container user value: user[:group].
func ValidUser(u string) error {
	if len(u) > 128 || !remoteUserRE.MatchString(u) {
		return errors.New("user must be a user name or ID, optionally :group (letters, digits, _ . -)")
	}
	return nil
}

// validateRemote checks the [[remote]] entries without touching the host.
func validateRemote(entries []remoteTOML) ([]RemoteGrant, error) {
	var out []RemoteGrant
	seen := map[string]bool{}
	auth := map[string]sshbridge.Auth{}
	for i, e := range entries {
		where := fmt.Sprintf("[[remote]] #%d", i+1)
		if e.Name != "" {
			where = fmt.Sprintf("[[remote]] %q", e.Name)
		}
		g := RemoteGrant(e)
		if err := checkRemote(g); err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("[[remote]] name %q is listed more than once", e.Name)
		}
		seen[e.Name] = true
		if g.Host != "" {
			d, _ := g.Dest()
			key := strings.ToLower(d.String())
			if prev, ok := auth[key]; ok && prev != g.Auth() {
				return nil, fmt.Errorf("%s: entries for host %s must use the same password or identity", where, g.Host)
			}
			auth[key] = g.Auth()
		}
		out = append(out, g)
	}
	return out, nil
}

func checkRemote(g RemoteGrant) error {
	if !remoteNameRE.MatchString(g.Name) {
		return errors.New("name must be 1-63 characters of a-z, 0-9, '.' and '-', starting with a letter or digit")
	}
	if g.Host == "" && g.Target == "" {
		return errors.New(`host and target are both missing; set target for this host, or host = "localhost" for this host's shell`)
	}
	if g.Host != "" {
		if err := checkRemoteHost(g.Host); err != nil {
			return err
		}
		if _, err := g.Dest(); err != nil {
			return err
		}
	}
	if g.Target != "" {
		if err := ValidTarget(g.Target); err != nil {
			return err
		}
	}
	if g.User != "" {
		if g.Target == "" {
			return errors.New("user applies to container targets; for the host shell write host = \"user@host\"")
		}
		if err := ValidUser(g.User); err != nil {
			return err
		}
	}
	if (g.Password != "" || g.Identity != "") && g.Host == "" {
		return errors.New("password and identity need host; local targets use no ssh")
	}
	if err := g.Auth().Validate(); err != nil {
		return err
	}
	if g.Identity != "" && !remoteWordRE.MatchString(g.Identity) {
		return errors.New("identity may only contain letters, digits and . _ / ~ + @ : = -")
	}
	if g.Agentbox != "" {
		if g.Host == "" || g.Target == "" {
			return errors.New("agentbox applies only to a target on another host (host and target set)")
		}
		if err := checkRemoteWord("agentbox", g.Agentbox); err != nil {
			return err
		}
		if !strings.HasPrefix(g.Agentbox, "/") && !strings.HasPrefix(g.Agentbox, "~/") {
			return errors.New("agentbox must be an absolute path or start with ~/")
		}
	}
	return nil
}

func checkRemoteHost(h string) error {
	switch {
	case len(h) > maxRemoteField:
		return errors.New("host is too long")
	case strings.HasPrefix(h, "-"):
		return errors.New("host must not start with '-'")
	}
	for _, r := range h {
		if r <= ' ' || r == 0x7f || r > 0x7e {
			return errors.New("host must not contain whitespace, control or non-ASCII characters")
		}
	}
	return nil
}

func checkRemoteWord(key, v string) error {
	switch {
	case v == "":
		return fmt.Errorf("%s is empty", key)
	case len(v) > maxRemoteField:
		return fmt.Errorf("%s is too long", key)
	case strings.HasPrefix(v, "-"):
		return fmt.Errorf("%s must not start with '-'", key)
	case !remoteWordRE.MatchString(v):
		return fmt.Errorf("%s may only contain letters, digits and . _ / ~ + @ : = -", key)
	}
	return nil
}

// CheckRemoteFiles is the host-touching part of [[remote]] validation,
// run by `grant check` (not by Parse, so a moved key never blocks a
// session): identity files must exist as regular files and not be
// accessible by others, since ssh ignores such keys.
func CheckRemoteFiles(entries []RemoteGrant) error {
	for _, g := range entries {
		if g.Identity == "" {
			continue
		}
		p := sshbridge.ExpandHome(g.Identity)
		st, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("[[remote]] %q: identity %s: %w", g.Name, g.Identity, err)
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("[[remote]] %q: identity %s is not a regular file", g.Name, g.Identity)
		}
		if perm := st.Mode().Perm(); perm&0o077 != 0 {
			return fmt.Errorf("[[remote]] %q: identity %s has permissions %04o; ssh ignores private keys accessible by others (chmod 600 %s)", g.Name, g.Identity, perm, g.Identity)
		}
	}
	return nil
}

// LoadRemote reads the [[remote]] entries for (canonical, profile)
// without validating mounts, devices or other host-derived resources, so
// the bridge can re-check authorization on every open. A missing file
// yields no entries. Decode errors (TOML, unknown keys, workspace
// mismatch, any invalid [[remote]] entry) are returned as *FileError.
func LoadRemote(canonical, profile string) ([]RemoteGrant, error) {
	f, err := loadDecoded(canonical, profile)
	return f.remote, err
}

// FindRemote returns the entry named name, or false.
func FindRemote(entries []RemoteGrant, name string) (RemoteGrant, bool) {
	for _, e := range entries {
		if e.Name == name {
			return e, true
		}
	}
	return RemoteGrant{}, false
}

// passwordRE matches a TOML password value: a basic or literal
// single-line string.
var passwordRE = regexp.MustCompile(`(?m)(\bpassword\s*=\s*)("""[\s\S]*?"""|'''[\s\S]*?'''|"(?:[^"\\\n]|\\.)*"|'[^'\n]*')`)

// RedactPasswords replaces every password value in grant TOML source with
// a placeholder, for display (grant show).
func RedactPasswords(data []byte) []byte {
	return passwordRE.ReplaceAll(data, []byte(`${1}"<hidden>"`))
}
