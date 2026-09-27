// Package envver is the container environment version: a compatibility
// epoch plus an in-epoch revision (plan 260927-retain-states).
package envver

import (
	"fmt"
	"strconv"
	"strings"
)

// Unversioned is the display form for builds that have no GHCR revision.
const Unversioned = "unversioned"

// Version is a (compat epoch, revision) pair. Revision 0 means the
// image was not published by the GHCR flow and cannot be auto-upgraded.
type Version struct {
	Epoch    int
	Revision int
}

// String renders e3-r18, or unversioned when Revision is 0.
func (v Version) String() string {
	if !v.Versioned() {
		return Unversioned
	}
	return fmt.Sprintf("e%d-r%d", v.Epoch, v.Revision)
}

// Versioned reports whether a GHCR revision is present.
func (v Version) Versioned() bool {
	return v.Epoch > 0 && v.Revision > 0
}

// Compare returns -1 if v is older than other, 0 if equal, 1 if newer.
// Unversioned values are not ordered against published revisions.
func (v Version) Compare(other Version) int {
	if v.Epoch < other.Epoch {
		return -1
	}
	if v.Epoch > other.Epoch {
		return 1
	}
	if v.Revision < other.Revision {
		return -1
	}
	if v.Revision > other.Revision {
		return 1
	}
	return 0
}

// Parse accepts e3-r18 or unversioned.
func Parse(s string) (Version, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == Unversioned {
		return Version{}, nil
	}
	if !strings.HasPrefix(s, "e") {
		return Version{}, fmt.Errorf("invalid environment version %q", s)
	}
	rest := s[1:]
	epochStr, revStr, ok := strings.Cut(rest, "-r")
	if !ok {
		return Version{}, fmt.Errorf("invalid environment version %q", s)
	}
	epoch, err := strconv.Atoi(epochStr)
	if err != nil || epoch <= 0 {
		return Version{}, fmt.Errorf("invalid environment version %q", s)
	}
	rev, err := strconv.Atoi(revStr)
	if err != nil || rev <= 0 {
		return Version{}, fmt.Errorf("invalid environment version %q", s)
	}
	return Version{Epoch: epoch, Revision: rev}, nil
}
