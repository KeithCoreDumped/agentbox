package cli

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/container"
)

// Confirmations replace --allow-shadow, --overwrite-components and
// --rebuild; without a terminal a needed confirmation exits 2 (plan
// 261102-container-replacement §2.2).
func TestMaintenanceConfirmationExitCodes(t *testing.T) {
	var errb bytes.Buffer
	need := &container.ConfirmationRequiredError{Prompt: container.Prompt{Summary: "New mounts would hide existing content:", Items: []string{"/data"}, Question: "Continue?"}}
	if code := maintenanceFailure("grant apply", fmt.Errorf("wrapped: %w", need), "/ws", &errb); code != 2 || !strings.Contains(errb.String(), "/data") || !strings.Contains(errb.String(), "--yes") {
		t.Fatalf("confirmation required: %d %q", code, errb.String())
	}
	errb.Reset()
	if code := maintenanceFailure("reset", container.ErrDeclined, "/ws", &errb); code != 1 {
		t.Fatalf("declined: %d", code)
	}
	if code := maintenanceFailure("reset", errors.New("boom"), "/ws", &errb); code != 1 || !strings.Contains(errb.String(), "reset failed: boom") {
		t.Fatalf("failure: %q", errb.String())
	}
	if o := maintenanceOptions(false, &errb); o.Yes || o.Confirm != nil {
		t.Fatal("non-terminal options must not prompt")
	}
	if o := maintenanceOptions(true, &errb); !o.Yes {
		t.Fatal("--yes lost")
	}
}

func TestMaintenanceArgs(t *testing.T) {
	var errb bytes.Buffer
	for _, tc := range []struct {
		args     []string
		allowAll bool
		code     int
		yes, all bool
	}{
		{[]string{"--yes", "/ws"}, true, 0, true, false},
		{[]string{"-y"}, false, 0, true, false},
		{[]string{"--all"}, true, 0, false, true},
		{[]string{"--all", "/ws"}, true, 2, false, false},
		{[]string{"--all"}, false, 2, false, false},
		{[]string{"--rebuild"}, true, 2, false, false},
		{[]string{"--allow-shadow"}, false, 2, false, false},
		{[]string{"--overwrite-components"}, true, 2, false, false},
	} {
		_, yes, all, code := parseMaintenanceArgs(tc.args, tc.allowAll, &errb)
		if code != tc.code || (code == 0 && (yes != tc.yes || all != tc.all)) {
			t.Errorf("%v: code %d yes %v all %v", tc.args, code, yes, all)
		}
	}
}

func TestRollbackAndPruneAreRemoved(t *testing.T) {
	for _, args := range [][]string{{"rollback", "--generation", "1"}, {"prune"}} {
		var out bytes.Buffer
		if code := Run(args, &out, &out); code == 0 {
			t.Fatalf("%v accepted", args)
		}
	}
	var out bytes.Buffer
	Run([]string{"help"}, &out, &out)
	for _, gone := range []string{"rollback", "prune", "--rebuild", "--allow-shadow", "--overwrite-components", "generation"} {
		if strings.Contains(out.String(), gone) {
			t.Errorf("help still mentions %s", gone)
		}
	}
}
