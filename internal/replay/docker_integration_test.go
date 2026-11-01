package replay

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Real-Docker replay test. Opt in with:
//
//	AGENTBOX_REPLAY_DOCKER=1 \
//	ABX_REPLAY_OLD_IMAGE=<old base> ABX_REPLAY_NEW_IMAGE=<new base> \
//	go test ./internal/replay -run TestDockerReplay -v -timeout 60m
//
// ABX_REPLAY_SCRIPT optionally names a shell script run as root in the old
// container before planning (default: testdata/mutate-basic.sh).
// ABX_REPLAY_NEW_PREP runs a script in the new container before replay;
// ABX_REPLAY_EXPECT_FAIL=1 tolerates failed items and ABX_REPLAY_RESUME_FIX
// runs a fix script in the new container, then resumes from the journal. ABX_REPLAY_KEEP=1
// keeps the containers. ABX_REPLAY_OLD_ARGS adds docker run arguments
// (for example grant-like bind mounts) for the old container. Every container is named abx-replay-test-*.
func TestDockerReplay(t *testing.T) {
	if os.Getenv("AGENTBOX_REPLAY_DOCKER") != "1" {
		t.Skip("set AGENTBOX_REPLAY_DOCKER=1 to run against local Docker")
	}
	oldImage, newImage := os.Getenv("ABX_REPLAY_OLD_IMAGE"), os.Getenv("ABX_REPLAY_NEW_IMAGE")
	if oldImage == "" || newImage == "" {
		t.Fatal("ABX_REPLAY_OLD_IMAGE and ABX_REPLAY_NEW_IMAGE are required")
	}
	ctx := context.Background()
	d := CLI{}
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1000000)
	oldName := "abx-replay-test-old-" + suffix
	newName := "abx-replay-test-new-" + suffix
	start := func(name, image string, extra ...string) {
		args := append([]string{"run", "-d", "--name", name}, extra...)
		args = append(args, "--entrypoint", "sleep", image, "infinity")
		out, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("start %s: %v: %s", name, err, out)
		}
	}
	cleanup := func(name string) {
		if os.Getenv("ABX_REPLAY_KEEP") == "1" {
			t.Logf("kept container %s", name)
			return
		}
		_ = exec.Command("docker", "rm", "-f", name).Run()
	}
	start(oldName, oldImage, strings.Fields(os.Getenv("ABX_REPLAY_OLD_ARGS"))...)
	t.Cleanup(func() { cleanup(oldName) })

	script := ""
	if b, err := os.ReadFile("testdata/mutate-basic.sh"); err == nil {
		script = string(b)
	} else {
		t.Fatal(err)
	}
	if f := os.Getenv("ABX_REPLAY_SCRIPT"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		script = string(b)
	}
	t0 := time.Now()
	var out bytes.Buffer
	if err := d.Exec(ctx, oldName, []string{"sh", "-s"}, strings.NewReader(script), &out, &out); err != nil {
		t.Fatalf("mutate old container: %v\n%s", err, lastLines(out.String(), 40))
	}
	t.Logf("mutations: %s", time.Since(t0).Round(time.Second))

	var progress bytes.Buffer
	t0 = time.Now()
	p, err := Prepare(ctx, PlanInput{Docker: d, Source: oldName, BaseImage: oldImage, Progress: &progress})
	if err != nil {
		t.Fatalf("prepare: %v\n%s", err, progress.String())
	}
	t.Logf("prepare: %s, baseline: %s", time.Since(t0).Round(time.Millisecond), p.Baseline)
	t.Logf("confirmation:\n%s%s", ConfirmText(p, oldName, "old", "new"), ConfirmQuestion)
	reasons := map[string]int{}
	for _, f := range p.Filtered {
		reasons[f.Reason]++
		if !strings.Contains(f.Reason, "npm package") {
			t.Logf("filtered %s: %s", f.Path, f.Reason)
		}
	}
	t.Logf("filtered by reason: %v", reasons)
	dumpPlan(t, p)

	start(newName, newImage)
	t.Cleanup(func() { cleanup(newName) })
	if f := os.Getenv("ABX_REPLAY_NEW_PREP"); f != "" {
		// Stand-in for packages of the new base (failure injection).
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if err := d.Exec(ctx, newName, []string{"sh", "-s"}, bytes.NewReader(b), &out, &out); err != nil {
			t.Fatalf("prepare new container: %v\n%s", err, lastLines(out.String(), 40))
		}
	}
	dir := t.TempDir()
	if v := os.Getenv("ABX_REPLAY_DIR"); v != "" {
		dir = v
	}
	t0 = time.Now()
	rep, err := Run(ctx, RunInput{Docker: d, Plan: p, Source: oldName, Target: newName, Dir: dir, Progress: &progress})
	if err != nil {
		t.Fatalf("run: %v\n%s", err, progress.String())
	}
	t.Logf("run: %s\nprogress:\n%s\nreport:\n%s", time.Since(t0).Round(time.Millisecond), progress.String(), rep.String())

	for _, c := range [][]string{{"dpkg", "--audit"}, {"apt-get", "check"}} {
		o, err := execOut(ctx, d, newName, c, nil)
		t.Logf("%s: err=%v out=%q", strings.Join(c, " "), err, strings.TrimSpace(o))
		if err != nil || (c[0] == "dpkg" && strings.TrimSpace(o) != "") {
			t.Errorf("%s not clean", strings.Join(c, " "))
		}
	}
	if os.Getenv("ABX_REPLAY_EXPECT_FAIL") == "" && !rep.OK() {
		t.Errorf("report has failures")
	}
	if hook := os.Getenv("ABX_REPLAY_RESUME_FIX"); hook != "" && !rep.OK() {
		// Fix the failure in the new container and rerun from the journal.
		b, err := os.ReadFile(hook)
		if err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if err := d.Exec(ctx, newName, []string{"sh", "-s"}, bytes.NewReader(b), &out, &out); err != nil {
			t.Fatalf("fix: %v\n%s", err, out.String())
		}
		progress.Reset()
		rep2, err := Run(ctx, RunInput{Docker: d, Source: oldName, Target: newName, Dir: dir, Progress: &progress})
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		t.Logf("resume progress:\n%s\nresume report:\n%s", progress.String(), rep2.String())
		if !rep2.OK() {
			t.Errorf("resumed report still has failures")
		}
	}
}

func dumpPlan(t *testing.T, p *Plan) {
	t.Logf("plan: aptInstall=%v aptRemove=%v npm=%v pip=%v debs=%v", p.AptInstall, p.AptRemove, p.Npm, p.Pip, p.Debs)
	for _, c := range p.Copy {
		t.Logf("copy %s %s", c.Type, c.Path)
	}
	for _, g := range []struct {
		n string
		l []PathChange
	}{{"etc", p.Etc}, {"usr", p.Usr}, {"localBase", p.LocalBase}} {
		for _, c := range g.l {
			t.Logf("%s %s %s", g.n, c.Kind, c.Path)
		}
	}
}

// TestDockerInspect prints the plan of an existing container against its own
// image baseline: after a replay it shows what the new container has beyond
// the new base (ABX_REPLAY_INSPECT=<container>).
func TestDockerInspect(t *testing.T) {
	name := os.Getenv("ABX_REPLAY_INSPECT")
	if os.Getenv("AGENTBOX_REPLAY_DOCKER") != "1" || name == "" {
		t.Skip("set AGENTBOX_REPLAY_DOCKER=1 and ABX_REPLAY_INSPECT")
	}
	p, err := Prepare(context.Background(), PlanInput{Docker: CLI{}, Source: name, BaseImage: os.Getenv("ABX_REPLAY_OLD_IMAGE")})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("baseline: %s unavailable: %q", p.Baseline, p.Unavailable)
	dumpPlan(t, p)
	t.Logf("npmLinks=%v npmRemoved=%v pipRemoved=%v", p.NpmLinks, p.NpmRemoved, p.PipRemoved)
}
