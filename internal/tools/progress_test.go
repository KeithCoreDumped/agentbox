package tools

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/release"
)

// syncBuffer is written by the progress reporter goroutine and read by tests.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// minimalELF is a header-only linux/amd64 ELF executable: enough for
// CheckELF on any test host, never executed.
func minimalELF() []byte {
	b := make([]byte, 64)
	copy(b, "\x7fELF")
	b[4], b[5], b[6] = 2, 1, 1
	binary.LittleEndian.PutUint16(b[16:], 2)
	binary.LittleEndian.PutUint16(b[18:], 62)
	binary.LittleEndian.PutUint32(b[20:], 1)
	binary.LittleEndian.PutUint16(b[52:], 64)
	binary.LittleEndian.PutUint16(b[54:], 56)
	binary.LittleEndian.PutUint16(b[58:], 64)
	return b
}

// ghFixture pins gh to a header-only ELF archive at location.
func ghFixture(t *testing.T, location string) ([]byte, *release.Manifest) {
	t.Helper()
	elf := minimalELF()
	raw := archiveFixture(t, []*tar.Header{{Name: "gh_1.2.3/bin/gh", Mode: 0o755, Size: int64(len(elf)), Typeflag: tar.TypeReg}}, [][]byte{elf})
	sum := sha256.Sum256(raw)
	tool := release.Tool{Version: "1.2.3", Artifacts: map[string]release.ToolArtifact{"linux/amd64": {URL: location, SHA256: hex.EncodeToString(sum[:])}}}
	return raw, &release.Manifest{Tools: map[string]release.Tool{"gh": tool}}
}

func fastProgress(t *testing.T) {
	t.Helper()
	oldInterval, oldStall, oldPoll := progressInterval, stallAfter, lockPoll
	progressInterval, stallAfter, lockPoll = 20*time.Millisecond, 60*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { progressInterval, stallAfter, lockPoll = oldInterval, oldStall, oldPoll })
}

func noTempDirs(t *testing.T, name string) {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Join(paths.ToolsDir(), name))
	for _, d := range entries {
		if strings.HasPrefix(d.Name(), ".tmp-") {
			t.Fatalf("staging directory left behind: %s", d.Name())
		}
	}
}

func TestPrepareMacOSDownloadsOnlyToolsTheHostHas(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	location := "https://user:secret@fixture.invalid/gh.tar.gz?token=abc"
	raw, manifest := ghFixture(t, location)
	var requests []string
	fakeHTTP(t, func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.URL.Path)
		resp := response(raw, 200)
		resp.ContentLength = int64(len(raw))
		return resp, nil
	})
	var out syncBuffer
	o := Options{GOOS: "darwin", Arch: "amd64", Manifest: manifest, Progress: &out, Resolve: func(name string) string {
		if name == "gh" {
			return "/opt/homebrew/bin/gh"
		}
		return ""
	}}
	for _, name := range []string{"uv", "claude", "codex", "grok", "ccstatusline"} {
		e, err := prepare(name, o)
		if err != nil || e.Problem != ProblemHostMissing || e.Reason != HostMissingReason || e.Directory != "" {
			t.Fatalf("%s without host tool: %+v %v", name, e, err)
		}
	}
	if len(requests) != 0 {
		t.Fatalf("tools absent on the host were downloaded: %v", requests)
	}
	e, err := prepare("gh", o)
	if err != nil || e.Directory == "" || e.Method != "download" || e.Version != "1.2.3" || e.Problem != "" {
		t.Fatalf("host gh not downloaded: %+v %v", e, err)
	}
	got := out.String()
	for _, want := range []string{"agentbox: downloading gh 1.2.3 Linux amd64 artifact from fixture.invalid", "agentbox: downloaded gh 1.2.3", "verified and published"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	for _, secret := range []string{"secret", "token", "gh.tar.gz"} {
		if strings.Contains(got, secret) {
			t.Errorf("progress leaked %q: %q", secret, got)
		}
	}
	// A published version is reused silently.
	out = syncBuffer{}
	o.Progress = &out
	if _, err = prepare("gh", o); err != nil || len(requests) != 1 || out.String() != "" {
		t.Fatalf("reuse: requests=%d out=%q err=%v", len(requests), out.String(), err)
	}
}

func TestPrepareNetworkFailureFallsBackWithProxyHint(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, manifest := ghFixture(t, "https://fixture.invalid/gh.tar.gz")
	fakeHTTP(t, func(*http.Request) (*http.Response, error) { return nil, errors.New("dial tcp: i/o timeout") })
	var out syncBuffer
	o := Options{GOOS: "darwin", Arch: "amd64", Manifest: manifest, Progress: &out, Resolve: func(string) string { return "/usr/local/bin/gh" }}
	e, err := prepare("gh", o)
	if err != nil || e.Problem != ProblemUnavailable || !e.Network || e.Directory != "" || !strings.Contains(e.Reason, "fixture.invalid") {
		t.Fatalf("no previous version: %+v %v", e, err)
	}
	if got := out.String(); !strings.Contains(got, "gh is unavailable") || !strings.Contains(got, MirrorHint) {
		t.Fatalf("missing failure guidance: %q", got)
	}
	if _, err := Ensure(paths.ToolsDir(), fileSource(t, "gh", "2.0.0", "old-gh")); err != nil {
		t.Fatal(err)
	}
	out = syncBuffer{}
	o.Progress = &out
	e, err = prepare("gh", o)
	if err != nil || e.Problem != ProblemFallback || !e.Network || e.Version != "2.0.0" || !strings.Contains(e.Warning, "using currently published version") {
		t.Fatalf("fallback: %+v %v", e, err)
	}
	if got := out.String(); !strings.Contains(got, "using previously published version") || !strings.Contains(got, MirrorHint) {
		t.Fatalf("missing fallback result: %q", got)
	}
	noTempDirs(t, "gh")
}

// stallingBody delivers its data only after a delay, like a stuck mirror.
type stallingBody struct {
	delay time.Duration
	r     io.Reader
	once  sync.Once
}

func (s *stallingBody) Read(b []byte) (int, error) {
	s.once.Do(func() { time.Sleep(s.delay) })
	return s.r.Read(b)
}
func (s *stallingBody) Close() error { return nil }

func TestDownloadReportsStallAndCompletionWithoutTimeLimit(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fastProgress(t)
	raw, manifest := ghFixture(t, "https://fixture.invalid/gh.tar.gz")
	fakeHTTP(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, ContentLength: int64(len(raw)), Header: make(http.Header), Body: &stallingBody{delay: 300 * time.Millisecond, r: bytes.NewReader(raw)}}, nil
	})
	var out syncBuffer
	e, err := download("gh", "", Options{Arch: "amd64", Manifest: manifest, Progress: &out})
	if err != nil || e.Directory == "" {
		t.Fatalf("%+v %v", e, err)
	}
	got := out.String()
	for _, want := range []string{"gh 1.2.3: no data from fixture.invalid", "Press Ctrl-C to abort", MirrorHint, "downloaded gh 1.2.3"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

func TestDownloadInterruptCleansUpAndReleasesLock(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fastProgress(t)
	_, manifest := ghFixture(t, "https://fixture.invalid/gh.tar.gz")
	started := make(chan struct{}, 1)
	fakeHTTP(t, func(r *http.Request) (*http.Response, error) {
		started <- struct{}{}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	var out syncBuffer
	run := t.TempDir()
	done := make(chan error, 1)
	go func() {
		_, err := Refresh(run, Options{GOOS: "darwin", Arch: "amd64", Manifest: manifest, Progress: &out, Context: ctx, Resolve: func(name string) string {
			if name == "gh" {
				return "/usr/local/bin/gh"
			}
			return ""
		}})
		done <- err
	}()
	<-started
	// The download runs outside the workspace refresh lock.
	sum := sha256.Sum256([]byte(run))
	if held, err := fslock.Held(filepath.Join(paths.LocksDir(), "tools-run-"+hex.EncodeToString(sum[:8])+".lock")); err != nil || held {
		t.Fatalf("refresh lock held during network I/O: %v %v", held, err)
	}
	cancel()
	if err := <-done; !errors.Is(err, ErrInterrupted) {
		t.Fatalf("interrupt: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "download interrupted; nothing was published") {
		t.Fatalf("missing interrupt result: %q", got)
	}
	noTempDirs(t, "gh")
	if _, err := os.Stat(filepath.Join(run, "tools.json")); !os.IsNotExist(err) {
		t.Fatalf("interrupted refresh wrote tools.json: %v", err)
	}
	if _, ok := CurrentEntry(paths.ToolsDir(), "gh"); ok {
		t.Fatal("interrupted download published a version")
	}
	unlock, ok, err := fslock.TryLock(filepath.Join(paths.ToolsDir(), "gh", ".lock"))
	if err != nil || !ok {
		t.Fatalf("tool lock not released: %v %v", ok, err)
	}
	unlock()
}

func TestDownloadWaitsForToolLockWithNotice(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fastProgress(t)
	raw, manifest := ghFixture(t, "https://fixture.invalid/gh.tar.gz")
	fakeHTTP(t, func(*http.Request) (*http.Response, error) { return response(raw, 200), nil })
	unlock, err := fslock.Lock(filepath.Join(paths.ToolsDir(), "gh", ".lock"))
	if err != nil {
		t.Fatal(err)
	}
	var out syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := download("gh", "", Options{Arch: "amd64", Manifest: manifest, Progress: &out, Context: ctx})
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "still waiting for another agentbox process preparing gh") {
		if time.Now().After(deadline) {
			t.Fatalf("no periodic lock notice: %q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "waiting for another agentbox process preparing gh; press Ctrl-C to abort") {
		t.Fatalf("missing first notice: %q", out.String())
	}
	cancel()
	if err := <-done; !errors.Is(err, ErrInterrupted) {
		t.Fatalf("cancelled lock wait: %v", err)
	}
	// After the holder releases the lock a waiting download proceeds.
	out = syncBuffer{}
	go func() {
		_, err := download("gh", "", Options{Arch: "amd64", Manifest: manifest, Progress: &out})
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, ok := CurrentEntry(paths.ToolsDir(), "gh"); !ok {
		t.Fatal("download after lock release not published")
	}
}

// Starts under the provisioning lock refresh Offline after Prepare ran
// outside it: no request, no lock wait, and only published versions.
func TestOfflineUsesOnlyPublishedVersions(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	raw, manifest := ghFixture(t, "https://fixture.invalid/gh.tar.gz")
	requests := 0
	fakeHTTP(t, func(r *http.Request) (*http.Response, error) {
		requests++
		return response(raw, 200), nil
	})
	var out syncBuffer
	o := Options{GOOS: "darwin", Arch: "amd64", Manifest: manifest, Progress: &out, Offline: true, Resolve: func(name string) string {
		if name == "gh" {
			return "/opt/homebrew/bin/gh"
		}
		return ""
	}}
	if e, err := prepare("gh", o); err != nil || e.Directory != "" || e.Problem != ProblemUnavailable || !strings.Contains(e.Reason, "not downloaded yet") {
		t.Fatalf("offline before publish: %+v %v", e, err)
	}
	if requests != 0 {
		t.Fatalf("offline prepare downloaded (%d requests)", requests)
	}
	online := o
	online.Offline = false
	if err := Prepare(online); err != nil || requests == 0 {
		t.Fatalf("Prepare: %v, %d requests", err, requests)
	}
	requests = 0
	e, err := prepare("gh", o)
	if err != nil || e.Directory == "" || e.Version != "1.2.3" || e.Problem != "" || requests != 0 {
		t.Fatalf("offline after publish: %+v %v (%d requests)", e, err, requests)
	}
	// A download in progress elsewhere holds the tool lock: Offline does not
	// wait for it and keeps the published version.
	unlock, err := fslock.Lock(filepath.Join(paths.ToolsDir(), "gh", ".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	done := make(chan Entry, 1)
	go func() { e, _ := prepare("gh", o); done <- e }()
	select {
	case e := <-done:
		if e.Directory == "" || e.Problem != ProblemFallback {
			t.Fatalf("offline with a held lock: %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("offline prepare waited for the tool lock")
	}
	if strings.Contains(out.String(), "cannot prepare") || strings.Contains(out.String(), "waiting") {
		t.Fatalf("offline printed progress: %q", out.String())
	}
}
