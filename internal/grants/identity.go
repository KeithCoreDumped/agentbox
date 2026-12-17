package grants

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Machine identity keys for host-bound licenses: mac_address and hostname.
// mac_address never enters the digest (the container's actual MAC is
// compared instead and changed in place); hostname enters it only when set.

// maxHostname is Linux HOST_NAME_MAX.
const maxHostname = 64

// ParseMAC validates a unicast, non-zero MAC address written as six
// two-digit hex groups separated by ':' or '-', and returns it in lower
// case with ':' separators. Globally administered addresses are allowed: a
// license may bind the address of a real network card.
func ParseMAC(s string) (string, error) {
	sep := ":"
	if strings.Contains(s, "-") {
		sep = "-"
	}
	parts := strings.Split(s, sep)
	if len(parts) != 6 {
		return "", fmt.Errorf("mac_address %q must be six two-digit hex groups separated by ':' or '-'", s)
	}
	var b [6]byte
	for i, p := range parts {
		if len(p) != 2 {
			return "", fmt.Errorf("mac_address %q must be six two-digit hex groups separated by ':' or '-'", s)
		}
		n, err := strconv.ParseUint(p, 16, 8)
		if err != nil {
			return "", fmt.Errorf("mac_address %q must be six two-digit hex groups separated by ':' or '-'", s)
		}
		b[i] = byte(n)
	}
	if b[0]&1 != 0 {
		return "", fmt.Errorf("mac_address %q is a multicast address; the lowest bit of the first byte must be 0", s)
	}
	if b == [6]byte{} {
		return "", fmt.Errorf("mac_address %q must not be all zeros", s)
	}
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4], b[5]), nil
}

// ParseHostname validates an RFC 1123 host name, which may contain '.'
// (a license may bind a fully qualified name): labels of letters, digits
// and '-', not starting or ending with '-', each at most 63 bytes, at most
// 64 bytes in total (Linux HOST_NAME_MAX). It returns the name in lower case.
func ParseHostname(s string) (string, error) {
	if s == "" {
		return "", errors.New("hostname must not be empty")
	}
	if len(s) > maxHostname {
		return "", fmt.Errorf("hostname %q is longer than %d bytes", s, maxHostname)
	}
	for _, label := range strings.Split(s, ".") {
		if label == "" {
			return "", fmt.Errorf("hostname %q has an empty label", s)
		}
		if len(label) > 63 {
			return "", fmt.Errorf("hostname %q has a label longer than 63 bytes", s)
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return "", fmt.Errorf("hostname %q has a label starting or ending with '-'", s)
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return "", fmt.Errorf("hostname %q may only contain letters, digits, '-' and '.'", s)
			}
		}
	}
	return strings.ToLower(s), nil
}

// EffectiveHostname is the container hostname a container created now
// gets: the grant's hostname, or the derived display hostname.
func (g Grant) EffectiveHostname(canonical, profile string) string {
	if g.Hostname != "" {
		return g.Hostname
	}
	if profile == "" {
		profile = workspace.DefaultProfile
	}
	return workspace.Hostname(canonical, profile)
}

// LoadHostname reads the hostname override without checking grant resource
// paths ("" when unset).
func LoadHostname(canonical, profile string) (string, error) {
	f, err := loadDecoded(canonical, profile)
	return f.hostname, err
}

// DeclaredMAC is a mac_address declared in a managed workspace's grant file.
type DeclaredMAC struct {
	Path      string
	Workspace string
	Profile   string
	MAC       string
}

// workspaceEntries lists managed workspaces; tests replace it.
var workspaceEntries = workspace.Entries

// DeclaredMACs lists the mac_address values in the grant files of managed
// workspaces, sorted by path. Files that cannot be read or whose
// mac_address is invalid are skipped: their own checks report them.
func DeclaredMACs() ([]DeclaredMAC, error) {
	entries, err := workspaceEntries()
	if err != nil {
		return nil, err
	}
	var out []DeclaredMAC
	for root, e := range entries {
		profile := e.Profile
		if profile == "" {
			profile = workspace.DefaultProfile
		}
		path := FilePath(root, profile)
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var f struct {
			MAC *string `toml:"mac_address"`
		}
		if _, err := toml.Decode(string(data), &f); err != nil || f.MAC == nil {
			continue
		}
		mac, err := ParseMAC(*f.MAC)
		if err != nil {
			continue
		}
		out = append(out, DeclaredMAC{Path: path, Workspace: root, Profile: profile, MAC: mac})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// DuplicateMACs groups the declared MACs used by more than one grant file.
func DuplicateMACs(declared []DeclaredMAC) map[string][]DeclaredMAC {
	by := map[string][]DeclaredMAC{}
	for _, d := range declared {
		by[d.MAC] = append(by[d.MAC], d)
	}
	for mac, ds := range by {
		if len(ds) < 2 {
			delete(by, mac)
		}
	}
	return by
}
