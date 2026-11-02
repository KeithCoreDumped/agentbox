package replay

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

// fixture returns (old base, old container, new container).
func fixture() (*fakeSys, *fakeSys, *fakeSys) {
	base := newFakeSys()
	for _, n := range []string{"bash", "tree", "less"} {
		base.packages[n] = "1.0"
		base.manual[n] = true
	}
	base.packages["libfoo:arm64"] = "1.0"
	base.files["/etc/bash.bashrc"] = fakeFile{typ: "f", content: "orig\n", mode: "644", owned: true}
	base.conffiles["/etc/bash.bashrc"] = md5hex("orig\n")
	base.put("/etc/passwd", "root:x:0:0\n")
	base.put("/etc/ssl/certs/ca-certificates.crt", "certs")
	base.put("/usr/local/bin/node", "node")
	base.put("/usr/local/bin/tool-from-base", "base tool")
	base.npm["npm"] = "10.0.0"

	old := base.clone()
	old.packages["htop"] = "3.4"
	old.manual["htop"] = true
	old.packages["mydeb"] = "0.1"
	old.manual["mydeb"] = true
	old.localOnly["mydeb"] = true
	old.lists = true
	delete(old.packages, "tree")
	delete(old.manual, "tree")
	old.npm["cowsay"] = "1.5.0"
	old.pip["six"] = "1.16.0"
	old.files["/etc/bash.bashrc"] = fakeFile{typ: "f", content: "orig\n# user\n", mode: "644", owned: true}
	old.put("/etc/passwd", "root:x:0:0\nme:x:501:20\n")
	old.put("/etc/ssl/certs/ca-certificates.crt", "certs+orb")
	old.put("/usr/local/share/ca-certificates/orbstack-root.crt", "orb")
	old.files["/etc/alternatives/pager"] = fakeFile{typ: "l", link: "/usr/bin/less", mode: "777"}
	old.files["/usr/local/bin/cowsay"] = fakeFile{typ: "l", link: "../lib/node_modules/cowsay/cli.js", mode: "777"}
	old.put("/usr/local/lib/node_modules/cowsay/cli.js", "js")
	old.put("/usr/local/lib/python3.13/dist-packages/six.py", "six")
	old.put("/usr/local/bin/mytool", "#!/bin/sh\n")
	old.files["/opt/mytool"] = fakeFile{typ: "d", mode: "755"}
	old.files["/opt/mytool/empty"] = fakeFile{typ: "d", mode: "755"}
	old.put("/opt/mytool/x", "x")
	old.put("/opt/conflict", "old")
	old.put("/usr/bin/handbuilt", "hb")
	old.put("/usr/local/bin/tool-from-base", "edited")
	old.put("/usr/local/share/ca-certificates/corp.crt", "corp")
	delete(old.files, "/usr/local/bin/node")

	nw := newFakeSys()
	for _, n := range []string{"bash", "tree", "less", "newpkg"} {
		nw.packages[n] = "2.0"
		nw.manual[n] = true
	}
	nw.files["/etc/bash.bashrc"] = fakeFile{typ: "f", content: "new\n", mode: "644", owned: true}
	nw.put("/usr/local/bin/node", "node2")
	nw.put("/opt/conflict", "new")
	nw.npm["npm"] = "11.0.0"
	nw.repo = map[string]string{"htop": "3.5", "bash": "2.0", "tree": "2.0"}
	nw.npmVersions["cowsay"] = []string{"1.6.0"}
	nw.pipVersions["six"] = []string{"1.16.0", "1.17.0"}
	return base, old, nw
}

func setup(t *testing.T) (*fakeDocker, *fakeSys, *fakeSys, *fakeSys) {
	t.Helper()
	base, old, nw := fixture()
	d := newFakeDocker()
	d.images["oldbase"] = base
	d.sys["old"] = old
	d.sys["new"] = nw
	return d, base, old, nw
}

func fixedNow() time.Time { return time.Date(2026, 11, 2, 3, 4, 5, 0, time.UTC) }

func TestPrepareLiveBaseline(t *testing.T) {
	d, _, _, _ := setup(t)
	p, err := Prepare(context.Background(), PlanInput{Docker: d, Source: "old", BaseImage: "oldbase", Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	if p.Unavailable != "" || !strings.HasPrefix(p.Baseline, "live collection") {
		t.Fatalf("baseline %q unavailable %q", p.Baseline, p.Unavailable)
	}
	if got := names(p.AptInstall); strings.Join(got, ",") != "htop" {
		t.Errorf("apt install %v", got)
	}
	if got := names(p.AptRemove); strings.Join(got, ",") != "tree" {
		t.Errorf("apt remove %v", got)
	}
	if got := names(p.Debs); strings.Join(got, ",") != "mydeb" {
		t.Errorf("debs %v", got)
	}
	if len(p.Npm) != 1 || p.Npm[0] != (LangChange{Name: "cowsay", Version: "1.5.0"}) {
		t.Errorf("npm %v", p.Npm)
	}
	if len(p.Pip) != 1 || p.Pip[0].Name != "six" {
		t.Errorf("pip %v", p.Pip)
	}
	var copies []string
	for _, c := range p.Copy {
		copies = append(copies, c.Path)
	}
	if strings.Join(copies, " ") != "/opt/conflict /opt/mytool /opt/mytool/empty /opt/mytool/x /usr/local/bin/mytool /usr/local/share/ca-certificates/corp.crt" {
		t.Errorf("copy %v", copies)
	}
	pathsOf := func(l []PathChange) string {
		var s []string
		for _, c := range l {
			s = append(s, c.Kind+":"+c.Path)
		}
		return strings.Join(s, " ")
	}
	if got := pathsOf(p.Etc); got != "modified:/etc/bash.bashrc" {
		t.Errorf("etc %s", got)
	}
	if got := pathsOf(p.Usr); got != "added:/usr/bin/handbuilt" {
		t.Errorf("usr %s", got)
	}
	if got := pathsOf(p.LocalBase); got != "modified:/usr/local/bin/tool-from-base deleted:/usr/local/bin/node" {
		t.Errorf("local base %s", got)
	}
	filtered := map[string]string{}
	for _, f := range p.Filtered {
		filtered[f.Path] = f.Reason
	}
	for _, path := range []string{"/etc/passwd", "/etc/ssl/certs/ca-certificates.crt", "/usr/local/share/ca-certificates/orbstack-root.crt",
		"/etc/alternatives/pager", "/usr/local/bin/cowsay", "/usr/local/lib/node_modules/cowsay/cli.js", "/usr/local/lib/python3.13/dist-packages/six.py"} {
		if filtered[path] == "" {
			t.Errorf("%s not filtered", path)
		}
	}
}

func TestConfirmText(t *testing.T) {
	p := &Plan{
		AptInstall: []AptChange{{Name: "a"}, {Name: "b"}, {Name: "c"}},
		Npm:        []LangChange{{Name: "cowsay"}},
		Pip:        []LangChange{{Name: "six"}},
		Copy:       []PathChange{{Path: "/opt/x", Type: "d"}, {Path: "/opt/x/y", Type: "f"}, {Path: "/usr/local/bin/z", Type: "f"}},
		Etc:        []PathChange{{Path: "/etc/bash.bashrc", Kind: KindModified}},
		Usr:        []PathChange{{Path: "/usr/bin/h", Kind: KindAdded}},
	}
	got := ConfirmText(p, "foo-3c9e1a7f02bd", "e2-r5", "e3-r1") + ConfirmQuestion + "\n"
	want := `Upgrading foo-3c9e1a7f02bd from e2-r5 to e3-r1 creates a new system environment.
Will try to restore: 3 apt packages, 1 npm package, 1 pip package, 2 files in /usr/local and /opt.
Will not restore (backed up and listed): 1 modified file in /etc, 1 file in /usr.
HOME, the workspace and grant mounts are not affected.
Continue? [y/N]
`
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	u := ConfirmText(&Plan{Unavailable: "old base image x is not available"}, "foo", "e2-r5", "e3-r1")
	if !strings.Contains(u, "cannot be determined: old base image x is not available") || !strings.Contains(u, "Nothing will be restored") {
		t.Errorf("unavailable text:\n%s", u)
	}
}

func TestPreparePrefersBaselineManifest(t *testing.T) {
	d, base, old, _ := setup(t)
	data, _ := json.Marshal(base.snapshotJSON())
	old.baseline = data
	delete(d.images, "oldbase")
	p, err := Prepare(context.Background(), PlanInput{Docker: d, Source: "old", BaseImage: "oldbase"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p.Baseline, "baseline manifest") || len(d.pulled) != 0 {
		t.Fatalf("baseline %q pulled %v", p.Baseline, d.pulled)
	}
	// Same result as the live collection.
	d2, _, _, _ := setup(t)
	p2, err := Prepare(context.Background(), PlanInput{Docker: d2, Source: "old", BaseImage: "oldbase"})
	if err != nil {
		t.Fatal(err)
	}
	p.Baseline, p2.Baseline = "", ""
	p.CreatedAt, p2.CreatedAt = time.Time{}, time.Time{}
	if !samePlan(p, p2) {
		a, _ := json.Marshal(p)
		b, _ := json.Marshal(p2)
		t.Errorf("manifest and live plans differ:\n%s\n%s", a, b)
	}
}

func TestPreparePullsOrReportsUnavailable(t *testing.T) {
	d, base, _, _ := setup(t)
	delete(d.images, "oldbase")
	d.remote["oldbase"] = base
	p, err := Prepare(context.Background(), PlanInput{Docker: d, Source: "old", BaseImage: "oldbase"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Unavailable != "" || len(d.pulled) != 1 {
		t.Fatalf("pull fallback: %q %v", p.Unavailable, d.pulled)
	}

	d, _, _, _ = setup(t)
	delete(d.images, "oldbase")
	p, err = Prepare(context.Background(), PlanInput{Docker: d, Source: "old", BaseImage: "oldbase"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.Unavailable, "not available") {
		t.Fatalf("unavailable = %q", p.Unavailable)
	}
	dir := t.TempDir()
	rep, err := Run(context.Background(), RunInput{Docker: d, Plan: p, Source: "old", Target: "new", Dir: dir, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK() || len(rep.NotMigrated) != 1 || len(rep.Restored) != 0 {
		t.Fatalf("report:\n%s", rep)
	}
	if calls := d.sys["new"].calls; len(calls) != 0 {
		t.Errorf("new container touched: %v", calls)
	}

	// A pulled image whose ID differs from the recorded one is refused.
	d, base, _, _ = setup(t)
	delete(d.images, "oldbase")
	d.remote["oldbase"] = base
	p, _ = Prepare(context.Background(), PlanInput{Docker: d, Source: "old", BaseImage: "oldbase", BaseImageID: "sha256:other"})
	if !strings.Contains(p.Unavailable, "not the recorded") {
		t.Fatalf("id mismatch: %q", p.Unavailable)
	}
}

func TestRunReportsFourGroups(t *testing.T) {
	d, _, _, nw := setup(t)
	ctx := context.Background()
	p, err := Prepare(ctx, PlanInput{Docker: d, Source: "old", BaseImage: "oldbase"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rep, err := Run(ctx, RunInput{Docker: d, Plan: p, Source: "old", Target: "new", Dir: dir, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	text := rep.String()
	if !rep.OK() {
		t.Fatalf("failed:\n%s", text)
	}
	for _, want := range []string{
		"apt-remove tree 1.0",
		"file /opt/mytool/x",
		"file /usr/local/bin/mytool",
		"pip six 1.16.0",
		"apt htop 3.4 -> 3.5: new base version",
		"npm cowsay 1.5.0 -> 1.6.0: cowsay@1.5.0 failed to install",
		"etc /etc/bash.bashrc: modified in /etc; not migrated",
		"usr /usr/bin/handbuilt: file not owned by any dpkg package; not migrated",
		"deb mydeb 0.1: not installed from an apt source",
		"file /opt/conflict: already exists in the new base; the old version is backed up",
		"file /usr/local/bin/tool-from-base: base file modified; not migrated",
		"file /usr/local/bin/node: deleted in the old container",
		"Failed (0)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report lacks %q:\n%s", want, text)
		}
	}
	if nw.files["/opt/mytool/x"].content != "x" || nw.files["/opt/mytool/empty"].typ != "d" || nw.files["/opt/conflict"].content != "new" {
		t.Errorf("files not replayed correctly: %v", nw.files)
	}
	if _, ok := nw.packages["tree"]; ok {
		t.Errorf("tree not removed")
	}
	if len(callsWith(nw, "update-ca-certificates")) != 1 {
		t.Errorf("update-ca-certificates not run: %v", nw.calls)
	}
	backup := filepath.Join(dir, "20261102-030405")
	for path, want := range map[string]string{"etc/bash.bashrc": "orig\n# user\n", "usr/bin/handbuilt": "hb", "opt/conflict": "old", "usr/local/bin/tool-from-base": "edited"} {
		b, err := os.ReadFile(filepath.Join(backup, path))
		if err != nil || string(b) != want {
			t.Errorf("backup %s = %q, %v", path, b, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, JournalFile)); !os.IsNotExist(err) {
		t.Errorf("journal left after success: %v", err)
	}
	for _, f := range []string{"report.txt", JournalFile} {
		if _, err := os.Stat(filepath.Join(backup, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestRunResumesAfterFailure(t *testing.T) {
	d, _, _, nw := setup(t)
	ctx := context.Background()
	nw.updateFails = true
	p, err := Prepare(ctx, PlanInput{Docker: d, Source: "old", BaseImage: "oldbase"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rep, err := Run(ctx, RunInput{Docker: d, Plan: p, Source: "old", Target: "new", Dir: dir, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK() || len(rep.Failed) != 2 {
		t.Fatalf("expected 2 apt failures:\n%s", rep)
	}
	if !strings.Contains(rep.String(), "retry: sudo apt-get install -y htop") || strings.Contains(rep.String(), "Nothing was changed") {
		t.Errorf("retry hints missing or outcome before a decision:\n%s", rep)
	}
	if !strings.Contains(rep.String(), "  file /opt/mytool/x\n") {
		t.Fatalf("first run did not copy files:\n%s", rep)
	}
	j, err := LoadJournal(dir)
	if err != nil || j == nil {
		t.Fatalf("journal: %v %v", j, err)
	}
	npmCalls := len(callsWith(nw, "npm install"))

	nw.updateFails = false
	rep, err = Run(ctx, RunInput{Docker: d, Source: "old", Target: "new", Dir: dir, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK() {
		t.Fatalf("resume failed:\n%s", rep)
	}
	if n := len(callsWith(nw, "npm install")); n != npmCalls {
		t.Errorf("npm re-run on resume: %d -> %d", npmCalls, n)
	}
	if _, err := os.Stat(filepath.Join(dir, JournalFile)); !os.IsNotExist(err) {
		t.Errorf("journal left: %v", err)
	}
	// Files the first run copied stay restored; they are not taken for
	// files of the new base and are not backed up again.
	text := rep.String()
	restored := text[:strings.Index(text, "Restored with a different version")]
	for _, f := range []string{"/opt/mytool/x", "/usr/local/bin/mytool", "/usr/local/share/ca-certificates/corp.crt"} {
		if !strings.Contains(restored, "  file "+f+"\n") || strings.Contains(text, f+": already exists") {
			t.Errorf("resumed report misplaces %s:\n%s", f, text)
		}
		if _, err := os.Stat(filepath.Join(dir, "20261102-030405", filepath.FromSlash(f[1:]))); !os.IsNotExist(err) {
			t.Errorf("%s backed up on resume: %v", f, err)
		}
	}
	if !strings.Contains(text, "file /opt/conflict: already exists in the new base") {
		t.Errorf("real conflict lost on resume:\n%s", text)
	}
	if n := len(callsWith(nw, "update-ca-certificates")); n != 1 {
		t.Errorf("update-ca-certificates ran %d times", n)
	}
}

// failedRun leaves an unfinished replay with two failed apt items.
func failedRun(t *testing.T) (string, *Report) {
	t.Helper()
	d, _, _, nw := setup(t)
	ctx := context.Background()
	nw.updateFails = true
	p, err := Prepare(ctx, PlanInput{Docker: d, Source: "old", BaseImage: "oldbase"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rep, err := Run(ctx, RunInput{Docker: d, Plan: p, Source: "old", Target: "new", Dir: dir, Now: fixedNow})
	if err != nil || rep.OK() {
		t.Fatalf("expected failures: %v\n%s", err, rep)
	}
	return dir, rep
}

func TestAcceptKeepsFailedItemsAndFinishesJournal(t *testing.T) {
	dir, rep := failedRun(t)
	if err := Accept(dir, rep); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(dir, "20261102-030405")
	report, _ := os.ReadFile(filepath.Join(backup, "report.txt"))
	for _, want := range []string{"retry: sudo apt-get install -y htop", "The new container is used although 2 items failed", "agentbox exec -- sudo apt-get"} {
		if !strings.Contains(string(report), want) {
			t.Errorf("report lacks %q:\n%s", want, report)
		}
	}
	if j, _ := LoadJournal(dir); j != nil {
		t.Fatal("unfinished journal left after accept")
	}
	j, err := LoadJournal(backup)
	if err != nil || j == nil || !j.Complete || !j.Accepted || j.Discarded {
		t.Fatalf("settled journal %+v %v", j, err)
	}
	if err := Accept(dir, nil); err != nil {
		t.Fatalf("second accept: %v", err)
	}
}

func TestDiscardKeepsReportAndStartsFresh(t *testing.T) {
	dir, rep := failedRun(t)
	got, err := Discard(dir, rep)
	backup := filepath.Join(dir, "20261102-030405")
	if err != nil || got != backup {
		t.Fatalf("discard = %q, %v", got, err)
	}
	report, _ := os.ReadFile(filepath.Join(backup, "report.txt"))
	if !strings.Contains(string(report), "Nothing was changed: 2 items failed") || !strings.Contains(string(report), "retry: sudo apt-get install -y htop") {
		t.Errorf("report:\n%s", report)
	}
	if _, err := os.Stat(filepath.Join(backup, "etc/bash.bashrc")); err != nil {
		t.Errorf("backups not kept: %v", err)
	}
	if j, _ := LoadJournal(dir); j != nil {
		t.Fatal("discarded journal would be resumed")
	}
	if j, _ := LoadJournal(backup); j == nil || !j.Discarded || j.Complete {
		t.Fatalf("settled journal %+v", j)
	}
	if again, err := Discard(dir, nil); err != nil || again != "" {
		t.Fatalf("second discard = %q, %v", again, err)
	}
}

// An interrupted restore finishes without the report in memory: the
// outcome is appended to the report Run wrote.
func TestDiscardWithoutReportAppendsOutcome(t *testing.T) {
	dir, _ := failedRun(t)
	if _, err := Discard(dir, nil); err != nil {
		t.Fatal(err)
	}
	report, _ := os.ReadFile(filepath.Join(dir, "20261102-030405", "report.txt"))
	if !strings.Contains(string(report), "Failed (2)") || !strings.Contains(string(report), "Nothing was changed: some items failed") {
		t.Errorf("report:\n%s", report)
	}
}

func TestRunConflictAndUnavailable(t *testing.T) {
	d, _, old, nw := setup(t)
	ctx := context.Background()
	old.packages["thirdparty"] = "9"
	old.manual["thirdparty"] = true
	nw.conflicts["htop"] = []string{"newpkg"}
	p, err := Prepare(ctx, PlanInput{Docker: d, Source: "old", BaseImage: "oldbase"})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Run(ctx, RunInput{Docker: d, Plan: p, Source: "old", Target: "new", Dir: t.TempDir(), Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	text := rep.String()
	if !strings.Contains(text, "apt htop 3.4: installing it would also remove newpkg from the new base") {
		t.Errorf("conflict missing:\n%s", text)
	}
	if !strings.Contains(text, "apt thirdparty 9: not available from the apt sources of the new container") {
		t.Errorf("unavailable missing:\n%s", text)
	}
	if _, ok := nw.packages["newpkg"]; !ok {
		t.Errorf("new base package removed")
	}
}

func TestRunNewTargetReplaysAgain(t *testing.T) {
	d, _, _, nw := setup(t)
	ctx := context.Background()
	nw.updateFails = true
	p, _ := Prepare(ctx, PlanInput{Docker: d, Source: "old", BaseImage: "oldbase"})
	dir := t.TempDir()
	if _, err := Run(ctx, RunInput{Docker: d, Plan: p, Source: "old", Target: "new", Dir: dir, Now: fixedNow}); err != nil {
		t.Fatal(err)
	}
	_, _, fresh := fixture()
	d.sys["new2"] = fresh
	rep, err := Run(ctx, RunInput{Docker: d, Source: "old", Target: "new2", Dir: dir, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK() || fresh.npm["cowsay"] != "1.6.0" || fresh.files["/opt/mytool/x"].content != "x" {
		t.Fatalf("new target not fully replayed:\n%s", rep)
	}
}

func TestParseSnapshotByteStrings(t *testing.T) {
	doc := `{"format":1,"arch":"arm64","packages":[["ii ","libc6:arm64","2.41"],["rc ","gone","1"]],"manual":["libc6:arm64"],
	"files":[{"p":"/opt/caf\u00c3\u00a9/\u00ff","t":"f","m":"644","u":0,"g":0,"s":1,"h":"aa"}],"npm":[],"pip":[]}`
	s, err := ParseSnapshot([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Files["/opt/café/\xff"]; !ok {
		t.Errorf("byte path not decoded: %v", s.Files)
	}
	if _, ok := s.Packages["libc6"]; !ok || !s.Manual["libc6"] {
		t.Errorf("arch qualifier not normalized: %v %v", s.Packages, s.Manual)
	}
	if _, ok := s.Packages["gone"]; ok {
		t.Errorf("rc package counted as installed")
	}
}

func TestParsePolicy(t *testing.T) {
	out := `htop:
  Installed: 3.4.1-5
  Candidate: 3.4.1-5
  Version table:
 *** 3.4.1-5 500
        500 http://deb.debian.org/debian trixie/main arm64 Packages
        100 /var/lib/dpkg/status
mydeb:
  Installed: 0.1
  Candidate: 0.1
  Version table:
 *** 0.1 100
        100 /var/lib/dpkg/status
missing:
  Installed: (none)
  Candidate: (none)
  Version table:
`
	pol := ParsePolicy(out)
	if pol["htop"].LocalOnly || !pol["mydeb"].LocalOnly || pol["missing"].Candidate != "(none)" || pol["missing"].LocalOnly {
		t.Errorf("policy: %+v", pol)
	}
}

func TestDiffConffiles(t *testing.T) {
	base := &Snapshot{Packages: map[string]Package{}, Manual: map[string]bool{}, Npm: map[string]NpmPackage{}, Pip: map[string]PipPackage{},
		Conffiles: map[string]string{}, Files: map[string]File{
			"/etc/gone.conf": {Path: "/etc/gone.conf", Type: "f", SHA256: "1", Owned: true},
			"/etc/rm.conf":   {Path: "/etc/rm.conf", Type: "f", SHA256: "1", Owned: true},
		}}
	cur := &Snapshot{Packages: map[string]Package{}, Manual: map[string]bool{}, Npm: map[string]NpmPackage{}, Pip: map[string]PipPackage{},
		Conffiles: map[string]string{"/etc/htoprc": "m1", "/etc/edited.conf": "m1", "/etc/rm.conf": "m1"}, Files: map[string]File{
			"/etc/htoprc":      {Path: "/etc/htoprc", Type: "f", SHA256: "1", MD5: "m1", Owned: true},
			"/etc/edited.conf": {Path: "/etc/edited.conf", Type: "f", SHA256: "2", MD5: "m2", Owned: true},
			"/etc/pkgfile":     {Path: "/etc/pkgfile", Type: "f", SHA256: "3", Owned: true},
			"/etc/rc2.d/S01x":  {Path: "/etc/rc2.d/S01x", Type: "l", Link: "../init.d/x"},
		}}
	p := Diff(base, cur)
	var got []string
	for _, e := range p.Etc {
		got = append(got, e.Kind+":"+e.Path)
	}
	// htoprc: unmodified conffile; pkgfile: dpkg file; gone.conf: purged
	// with its package; rm.conf: conffile deleted by the user.
	if strings.Join(got, " ") != "added:/etc/edited.conf deleted:/etc/rm.conf" {
		t.Errorf("etc = %v, filtered = %v", got, p.Filtered)
	}
}

func TestCollectorScriptParses(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	f := filepath.Join(t.TempDir(), "collect.sh")
	if err := os.WriteFile(f, []byte(CollectorScript), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(sh, "-n", f).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v: %s", err, out)
	}
}

func TestParseProvider(t *testing.T) {
	out := `Package: libcurl4
Versions: 

Reverse Depends: 
  libcurl4t64,libcurl4 8.14.1-2+deb13u7
Dependencies: 
Provides: 
Reverse Provides: 
libcurl4t64 8.14.1-2+deb13u7 (= 8.14.1-2+deb13u7)
libcurl4t64 8.14.1-2+deb13u5 (= 8.14.1-2+deb13u5)
`
	if got := parseProvider(out); got != "libcurl4t64" {
		t.Errorf("provider = %q", got)
	}
	if got := parseProvider(out + "otherpkg 1.0 (= 1.0)\n"); got != "" {
		t.Errorf("ambiguous provider = %q", got)
	}
	if got := parseProvider("Package: x\nReverse Provides: \n"); got != "" {
		t.Errorf("no provider = %q", got)
	}
}
