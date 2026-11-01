// Package migrate walks a published revision chain and runs each
// check/apply/verify step (plan 260927-retain-states).
package migrate

import (
	"fmt"
	"strings"

	"github.com/KeithCoreDumped/agentbox/internal/release"
)

// ErrConflict is a user-installed component newer than the target.
type ErrConflict struct {
	Component string
	Have      string
	Want      string
}

func (e *ErrConflict) Error() string {
	return fmt.Sprintf("component %s is %s, newer than published %s; confirm the replacement when `agentbox upgrade` asks (or pass --yes), or keep the current version (the target revision will not be committed)",
		e.Component, e.Have, e.Want)
}

// ErrUnrecognized is a component whose installed version cannot be read.
type ErrUnrecognized struct {
	Component string
	Output    string
}

func (e *ErrUnrecognized) Error() string {
	return fmt.Sprintf("component %s version is unrecognizable (%q); refusing to upgrade", e.Component, e.Output)
}

// Chain returns the ordered migrations from `from` (exclusive) to `to`
// (inclusive). A gap, a downgrade, or an empty required step is an error.
func Chain(migrations []release.Migration, from, to int) ([]release.Migration, error) {
	if to < from {
		return nil, fmt.Errorf("target revision %d is behind current revision %d", to, from)
	}
	if to == from {
		return nil, nil
	}
	byFrom := map[int]release.Migration{}
	for _, m := range migrations {
		byFrom[m.From] = m
	}
	var out []release.Migration
	cur := from
	for cur < to {
		m, ok := byFrom[cur]
		if !ok || m.To <= cur {
			return nil, fmt.Errorf("missing migration chain from revision %d toward %d", cur, to)
		}
		if m.ID == "" {
			m.ID = fmt.Sprintf("%04d_to_%04d", m.From, m.To)
		}
		out = append(out, m)
		cur = m.To
	}
	if cur != to {
		return nil, fmt.Errorf("migration chain from %d overshoots target %d (landed at %d)", from, to, cur)
	}
	return out, nil
}

// ExecFunc runs argv in the target container and returns stdout.
type ExecFunc func(argv []string) (string, error)

// CopyFunc copies hostPath to guestPath inside the container, then
// atomically replaces dest (used for helper updates).
type CopyFunc func(hostPath, guestDest string) error

// DropProtocolFunc invalidates the host-side helper protocol cache.
type DropProtocolFunc func()

// Result is the outcome of one step.
type Result struct {
	MigrationID string
	StepID      string
	Skipped     bool
}

// RunStep executes one step. completed reports whether this step already
// finished (retry). overwrite allows replacing a newer user-installed
// component with the published version.
func RunStep(step release.Step, exec ExecFunc, copy CopyFunc, drop DropProtocolFunc, overwrite bool, wantVersion string, completed bool) (Result, error) {
	res := Result{StepID: step.ID}
	if completed {
		if err := verifyCompleted(step, exec, wantVersion); err == nil {
			res.Skipped = true
			return res, nil
		}
		// Recorded as done but the live state does not match; re-apply.
	}
	switch step.Kind {
	case "", "command", "component":
		if err := runCommandStep(step, exec, overwrite, wantVersion); err != nil {
			return res, err
		}
	case "helper":
		if copy == nil {
			return res, fmt.Errorf("helper step %s has no copy function", step.ID)
		}
		src, dst := step.HelperSrc, step.HelperDst
		if src == "" || dst == "" {
			return res, fmt.Errorf("helper step %s missing helperSrc/helperDst", step.ID)
		}
		if err := copy(src, dst); err != nil {
			return res, err
		}
		if drop != nil {
			drop()
		}
		if len(step.Verify) > 0 {
			if _, err := exec(step.Verify); err != nil {
				return res, fmt.Errorf("verify %s: %w", step.ID, err)
			}
		}
	default:
		return res, fmt.Errorf("unknown migration step kind %q", step.Kind)
	}
	return res, nil
}

func runCommandStep(step release.Step, exec ExecFunc, overwrite bool, wantVersion string) error {
	if len(step.Check) > 0 {
		out, err := exec(step.Check)
		if err == nil && wantVersion != "" {
			have := ParseCLIVersion(out)
			if have == "" {
				return &ErrUnrecognized{Component: componentName(step), Output: strings.TrimSpace(out)}
			}
			cmp := CompareVersions(have, wantVersion)
			if cmp > 0 && !overwrite {
				return &ErrConflict{Component: componentName(step), Have: have, Want: wantVersion}
			}
			if cmp == 0 {
				if len(step.Verify) > 0 {
					if _, verr := exec(step.Verify); verr != nil {
						return fmt.Errorf("verify %s: %w", step.ID, verr)
					}
				}
				return nil
			}
		}
	}
	if len(step.Apply) > 0 {
		if _, err := exec(step.Apply); err != nil {
			return fmt.Errorf("apply %s: %w", step.ID, err)
		}
	}
	if len(step.Verify) > 0 {
		out, err := exec(step.Verify)
		if err != nil {
			return fmt.Errorf("verify %s: %w", step.ID, err)
		}
		if wantVersion != "" {
			have := ParseCLIVersion(out)
			if have == "" {
				return &ErrUnrecognized{Component: componentName(step), Output: strings.TrimSpace(out)}
			}
			if CompareVersions(have, wantVersion) != 0 {
				return fmt.Errorf("verify %s: got %s, want %s", step.ID, have, wantVersion)
			}
		}
	}
	return nil
}

func verifyCompleted(step release.Step, exec ExecFunc, wantVersion string) error {
	switch step.Kind {
	case "", "command", "component":
		if len(step.Verify) > 0 {
			if exec == nil {
				return fmt.Errorf("completed step %s has no exec function", step.ID)
			}
			out, err := exec(step.Verify)
			if err != nil {
				return fmt.Errorf("verify %s: %w", step.ID, err)
			}
			if wantVersion != "" {
				have := ParseCLIVersion(out)
				if have == "" {
					return &ErrUnrecognized{Component: componentName(step), Output: strings.TrimSpace(out)}
				}
				if CompareVersions(have, wantVersion) != 0 {
					return fmt.Errorf("verify %s: got %s, want %s", step.ID, have, wantVersion)
				}
			}
			return nil
		}
		if len(step.Check) > 0 {
			if exec == nil {
				return fmt.Errorf("completed step %s has no exec function", step.ID)
			}
			out, err := exec(step.Check)
			if err != nil {
				return err
			}
			if wantVersion != "" {
				have := ParseCLIVersion(out)
				if have == "" {
					return &ErrUnrecognized{Component: componentName(step), Output: strings.TrimSpace(out)}
				}
				if CompareVersions(have, wantVersion) != 0 {
					return fmt.Errorf("check %s: got %s, want %s", step.ID, have, wantVersion)
				}
			}
			return nil
		}
		return fmt.Errorf("completed step %s has no check/verify", step.ID)
	case "helper":
		if len(step.Verify) == 0 {
			return fmt.Errorf("completed helper %s has no verify", step.ID)
		}
		if exec == nil {
			return fmt.Errorf("completed helper %s has no exec function", step.ID)
		}
		if _, err := exec(step.Verify); err != nil {
			return fmt.Errorf("verify %s: %w", step.ID, err)
		}
		return nil
	default:
		return fmt.Errorf("unknown migration step kind %q", step.Kind)
	}
}

func componentName(step release.Step) string {
	if step.Component != "" {
		return step.Component
	}
	return step.ID
}

// ParseCLIVersion returns the first token that looks like a dotted
// version in CLI --version output.
func ParseCLIVersion(output string) string {
	fields := strings.Fields(output)
	for _, f := range fields {
		f = strings.Trim(f, "v,()")
		if isVersionToken(f) {
			return f
		}
	}
	return ""
}

func isVersionToken(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return false
	}
	for i, p := range parts {
		if p == "" {
			return false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				if i == len(parts)-1 {
					return true
				}
				return false
			}
		}
	}
	return true
}

// CompareVersions returns -1/0/1 for a<b / a==b / a>b using dotted
// numeric prefix comparison.
func CompareVersions(a, b string) int {
	as, bs := versionParts(a), versionParts(b)
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		var av, bv int
		if i < len(as) {
			av = as[i]
		}
		if i < len(bs) {
			bv = bs[i]
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}
	return 0
}

func versionParts(s string) []int {
	s = strings.TrimPrefix(s, "v")
	var out []int
	cur := 0
	seen := false
	for _, c := range s {
		if c >= '0' && c <= '9' {
			cur = cur*10 + int(c-'0')
			seen = true
			continue
		}
		if c == '.' && seen {
			out = append(out, cur)
			cur = 0
			seen = false
			continue
		}
		break
	}
	if seen {
		out = append(out, cur)
	}
	return out
}
