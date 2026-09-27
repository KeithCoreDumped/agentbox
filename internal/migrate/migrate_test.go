package migrate

import (
	"errors"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/release"
)

func TestChain(t *testing.T) {
	ms := []release.Migration{
		{From: 1, To: 2, ID: "1to2"},
		{From: 2, To: 3, ID: "2to3"},
	}
	got, err := Chain(ms, 1, 3)
	if err != nil || len(got) != 2 || got[0].ID != "1to2" || got[1].ID != "2to3" {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := Chain(ms, 1, 4); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("gap err = %v", err)
	}
	if _, err := Chain(ms, 3, 2); err == nil || !strings.Contains(err.Error(), "behind") {
		t.Fatalf("downgrade err = %v", err)
	}
	empty, err := Chain(ms, 2, 2)
	if err != nil || empty != nil {
		t.Fatalf("equal = %v, %v", empty, err)
	}
}

func TestRunStepComponentInstall(t *testing.T) {
	var ran []string
	exec := func(argv []string) (string, error) {
		ran = append(ran, strings.Join(argv, " "))
		switch argv[0] {
		case "check":
			return "claude 1.0.0", nil
		case "apply":
			return "", nil
		case "verify":
			return "2.0.0 (Claude Code)", nil
		}
		return "", errors.New("unexpected")
	}
	step := release.Step{ID: "claude", Kind: "component", Component: "claude",
		Check: []string{"check"}, Apply: []string{"apply"}, Verify: []string{"verify"}}
	if _, err := RunStep(step, exec, nil, nil, false, "2.0.0", false); err != nil {
		t.Fatal(err)
	}
	if strings.Join(ran, ";") != "check;apply;verify" {
		t.Fatalf("ran %v", ran)
	}
}

func TestRunStepAlreadyAtTarget(t *testing.T) {
	var ran []string
	exec := func(argv []string) (string, error) {
		ran = append(ran, argv[0])
		return "2.0.0", nil
	}
	step := release.Step{ID: "claude", Check: []string{"check"}, Apply: []string{"apply"}, Verify: []string{"verify"}}
	if _, err := RunStep(step, exec, nil, nil, false, "2.0.0", false); err != nil {
		t.Fatal(err)
	}
	if strings.Join(ran, ",") != "check,verify" {
		t.Fatalf("ran %v, apply should be skipped", ran)
	}
}

func TestRunStepNewerConflict(t *testing.T) {
	exec := func(argv []string) (string, error) { return "3.0.0", nil }
	step := release.Step{ID: "claude", Component: "claude", Check: []string{"check"}, Apply: []string{"apply"}}
	_, err := RunStep(step, exec, nil, nil, false, "2.0.0", false)
	var c *ErrConflict
	if !errors.As(err, &c) {
		t.Fatalf("err = %v", err)
	}
	if _, err := RunStep(step, exec, nil, nil, true, "2.0.0", false); err != nil {
		t.Fatalf("overwrite should proceed: %v", err)
	}
}

func TestRunStepUnrecognized(t *testing.T) {
	exec := func(argv []string) (string, error) { return "not a version", nil }
	step := release.Step{ID: "claude", Component: "claude", Check: []string{"check"}}
	_, err := RunStep(step, exec, nil, nil, false, "2.0.0", false)
	var u *ErrUnrecognized
	if !errors.As(err, &u) {
		t.Fatalf("err = %v", err)
	}
}

func TestRunStepHelper(t *testing.T) {
	copied := false
	dropped := false
	exec := func(argv []string) (string, error) { return "ok", nil }
	_, err := RunStep(release.Step{
		ID: "exec", Kind: "helper", HelperSrc: "/src", HelperDst: "/dst", Verify: []string{"verify"},
	}, exec, func(src, dst string) error {
		copied = src == "/src" && dst == "/dst"
		return nil
	}, func() { dropped = true }, false, "", false)
	if err != nil || !copied || !dropped {
		t.Fatalf("copied=%v dropped=%v err=%v", copied, dropped, err)
	}
}

func TestRunStepCompletedSkipped(t *testing.T) {
	var ran []string
	exec := func(argv []string) (string, error) {
		ran = append(ran, argv[0])
		return "2.0.0", nil
	}
	res, err := RunStep(release.Step{
		ID: "x", Apply: []string{"apply"}, Verify: []string{"verify"},
	}, exec, nil, nil, false, "2.0.0", true)
	if err != nil || !res.Skipped {
		t.Fatalf("res=%v err=%v", res, err)
	}
	if strings.Join(ran, ",") != "verify" {
		t.Fatalf("ran %v, completed step must re-verify and skip apply", ran)
	}
}

func TestRunStepCompletedReappliesWhenVerifyFails(t *testing.T) {
	var ran []string
	exec := func(argv []string) (string, error) {
		ran = append(ran, argv[0])
		if argv[0] == "verify" && len(ran) == 1 {
			return "1.0.0", nil
		}
		if argv[0] == "verify" {
			return "2.0.0", nil
		}
		return "", nil
	}
	res, err := RunStep(release.Step{
		ID: "x", Apply: []string{"apply"}, Verify: []string{"verify"},
	}, exec, nil, nil, false, "2.0.0", true)
	if err != nil || res.Skipped {
		t.Fatalf("res=%v err=%v", res, err)
	}
	if strings.Join(ran, ",") != "verify,apply,verify" {
		t.Fatalf("ran %v", ran)
	}
}

func TestParseAndCompareVersions(t *testing.T) {
	if ParseCLIVersion("2.0.5 (Claude Code)") != "2.0.5" {
		t.Fatal(ParseCLIVersion("2.0.5 (Claude Code)"))
	}
	if CompareVersions("2.0.5", "2.0.5") != 0 || CompareVersions("3.0.0", "2.9.9") != 1 {
		t.Fatal("compare")
	}
	if CompareVersions("1.2", "1.2.0") != 0 {
		t.Fatal("pad")
	}
}
