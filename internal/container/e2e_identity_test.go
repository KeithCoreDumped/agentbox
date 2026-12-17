//go:build agentbox_e2e_volume && (darwin || linux)

package container

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// Docker end-to-end test of grant mac_address and hostname
// (docs/plans/261217-mac-hostname.md §7): create, stop/start, in-place MAC
// changes on running and stopped containers, removal, conflicts, failure
// recovery through an Engine API proxy, and preservation across grant
// apply, reset and upgrade replacements.
//
//	ABX_E2E=1 ABX_E2E_IMAGE=... go test -tags agentbox_e2e_volume -run TestE2EMACHostname -v ./internal/container/

func randomMAC(t *testing.T) string {
	var b [5]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4])
}

func (e *e2eEnv) identityGrant(root, body string, mounts ...string) {
	e.t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "workspace = %q\n%s", root, body)
	for _, m := range mounts {
		fmt.Fprintf(&b, "[[mount]]\npath = %q\nmode = \"ro\"\n", m)
	}
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// identity reads the MAC of eth0 and the hostname inside a running container.
func (e *e2eEnv) identity(id string) (mac, host string) {
	e.t.Helper()
	out := e.docker("exec", id, "sh", "-c", "cat /sys/class/net/eth0/address; hostname")
	lines := strings.Fields(out)
	if len(lines) != 2 {
		e.t.Fatalf("identity output %q", out)
	}
	return lines[0], lines[1]
}

func (e *e2eEnv) requireIdentity(step, id, mac, host string) {
	e.t.Helper()
	gotMAC, gotHost := e.identity(id)
	if gotMAC != mac || gotHost != host {
		e.t.Fatalf("%s: container %s has MAC %s hostname %s, want %s %s", step, shortImageID(id), gotMAC, gotHost, mac, host)
	}
	e.t.Logf("%s: MAC %s hostname %s", step, gotMAC, gotHost)
}

// requireNetwork checks the default route and that the gateway answers ARP
// (the container can reach its bridge).
func (e *e2eEnv) requireNetwork(step, id string) {
	e.t.Helper()
	out, err := runDocker("exec", id, "sh", "-c", `awk '$2=="00000000"{print $1}' /proc/net/route`)
	if err != nil || strings.TrimSpace(string(out)) != "eth0" {
		e.t.Fatalf("%s: no default route via eth0: %q %v", step, out, err)
	}
	// A TCP connect to the gateway resolves its MAC; the port need not be open.
	_, _ = runDocker("exec", id, "python3", "-c", `
import socket, struct
gw = None
for line in open('/proc/net/route').read().splitlines()[1:]:
    f = line.split()
    if f[1] == '00000000':
        gw = socket.inet_ntoa(struct.pack('<L', int(f[2], 16)))
s = socket.socket(); s.settimeout(2)
try: s.connect((gw, 9))
except Exception: pass
`)
	arp, _ := runDocker("exec", id, "cat", "/proc/net/arp")
	if !regexp.MustCompile(`0x2\s+([0-9a-f]{2}:){5}[0-9a-f]{2}`).Match(arp) {
		e.t.Fatalf("%s: gateway not reachable on the bridge:\n%s", step, arp)
	}
}

func (e *e2eEnv) keepMarkers(id string) {
	e.t.Helper()
	e.docker("exec", "-u", "0", id, "sh", "-c", "echo layer > /opt/abx-mac-layer && echo tmp > /tmp/abx-mac-tmp")
}

func (e *e2eEnv) requireMarkers(step, id string, tmp bool) {
	e.t.Helper()
	script := "cat /opt/abx-mac-layer"
	if tmp {
		script += " /tmp/abx-mac-tmp"
	}
	if out, err := runDocker("exec", id, "sh", "-c", script); err != nil {
		e.t.Fatalf("%s: writable layer or /tmp lost: %q %v", step, out, err)
	}
}

// engineProxy forwards Engine API requests to the real daemon socket. fail
// makes connect requests fail with 500; downgrade rewrites their version
// to /v1.44, where the daemon returns 200 and ignores the MAC.
type engineProxy struct {
	fail, downgrade atomic.Int32
	connects        atomic.Int32
}

func (e *e2eEnv) engineProxy() *engineProxy {
	e.t.Helper()
	endpoint, err := platform.DockerEndpoint(dockerBin)
	if err != nil {
		e.t.Fatal(err)
	}
	real, ok := strings.CutPrefix(endpoint, "unix://")
	if !ok {
		e.t.Skipf("docker endpoint %s is not a unix socket", endpoint)
	}
	dir, err := os.MkdirTemp("/tmp", "abx-mac-test-")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		e.t.Fatal(err)
	}
	p := &engineProxy{}
	target, _ := url.Parse("http://docker")
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", real)
	}}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/connect") {
			p.connects.Add(1)
			if p.fail.Load() > 0 {
				p.fail.Add(-1)
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"message":"injected connect failure"}`)
				return
			}
			if p.downgrade.Load() > 0 {
				p.downgrade.Add(-1)
				r.URL.Path = regexp.MustCompile(`^/v[0-9.]+/`).ReplaceAllString(r.URL.Path, "/v1.44/")
			}
		}
		rp.ServeHTTP(w, r)
	})}
	go srv.Serve(l)
	e.t.Cleanup(func() { srv.Close() })
	old := dockerEndpoint
	dockerEndpoint = func() (string, error) { return "unix://" + sock, nil }
	e.t.Cleanup(func() { dockerEndpoint = old })
	return p
}

func TestE2EMACHostname(t *testing.T) {
	e := e2eSetup(t)
	root := e.agentbox()
	const host = "abx-mac-test-host"
	mac1, mac2, mac3 := randomMAC(t), randomMAC(t), randomMAC(t)

	// 1. First create with MAC and hostname.
	e.identityGrant(root, fmt.Sprintf("mac_address = %q\nhostname = %q\n", strings.ToUpper(mac1), "ABX-MAC-TEST-HOST"))
	var log strings.Builder
	c, created, err := Ensure(root, "default", e.image, &log)
	if err != nil || !created {
		t.Fatalf("create: %v\n%s", err, log.String())
	}
	e.requireIdentity("create", c.ID, mac1, host)
	if a := Evaluate(root, "default", e.image); a.GrantApply || a.Blocked {
		t.Fatalf("fresh container: %+v", a.Findings)
	}
	if n := append(HostnameNotes(*c), MACNotes(*c)...); len(n) != 0 {
		t.Fatalf("fresh notes %v", n)
	}
	for i := 0; i < 2; i++ {
		if err := Stop(c.ID); err != nil {
			t.Fatal(err)
		}
		stopped, _ := inspectByNameOrID(c.ID)
		if a := Evaluate(root, "default", e.image); a.GrantApply {
			t.Fatalf("stopped container (reported MAC %q): %+v", stopped.MACs["bridge"], a.Findings)
		}
		if c, _, err = Ensure(root, "default", e.image, io.Discard); err != nil {
			t.Fatal(err)
		}
		e.requireIdentity(fmt.Sprintf("stop/start %d", i+1), c.ID, mac1, host)
	}

	// 2. In place on a running container.
	e.keepMarkers(c.ID)
	before := c.ID
	e.identityGrant(root, fmt.Sprintf("mac_address = %q\nhostname = %q\n", mac2, host))
	if a := Evaluate(root, "default", e.image); !a.GrantApply || !strings.Contains(findingsText(a), "reconnects the network in place") {
		t.Fatalf("MAC drift not reported: %+v", a.Findings)
	}
	plan, err := PlanApplyGrant(root, "default", e.image)
	if err != nil || !plan.InPlace() || len(plan.Prompts) != 1 {
		t.Fatalf("plan %+v %v", plan, err)
	}
	var out strings.Builder
	res, err := ApplyGrant(root, "default", e.image, Options{Yes: true}, &out)
	if err != nil || !res.Reconnected || res.Container.ID != before {
		t.Fatalf("in-place apply %+v %v\n%s", res, err, out.String())
	}
	t.Logf("in-place apply (running):\n%s", out.String())
	e.requireIdentity("in place, running", before, mac2, host)
	e.requireMarkers("in place, running", before, true)
	e.requireNetwork("in place, running", before)

	// 2b. In place on a stopped container.
	if err := Stop(before); err != nil {
		t.Fatal(err)
	}
	e.identityGrant(root, fmt.Sprintf("mac_address = %q\nhostname = %q\n", mac3, host))
	plan, err = PlanApplyGrant(root, "default", e.image)
	if err != nil || !plan.InPlace() || len(plan.Prompts) != 0 {
		t.Fatalf("stopped plan %+v %v", plan, err)
	}
	if res, err = ApplyGrant(root, "default", e.image, Options{}, io.Discard); err != nil || !res.Reconnected || res.Container.ID != before || res.Container.Running() {
		t.Fatalf("stopped in-place apply %+v %v", res, err)
	}
	if c, _, err = Ensure(root, "default", e.image, io.Discard); err != nil || c.ID != before {
		t.Fatalf("start after stopped apply: %v", err)
	}
	e.requireIdentity("in place, stopped", before, mac3, host)
	e.requireMarkers("in place, stopped", before, false)
	e.requireNetwork("in place, stopped", before)

	// 3. Removing mac_address lets Docker assign one; no drift afterwards.
	e.identityGrant(root, fmt.Sprintf("hostname = %q\n", host))
	if res, err = ApplyGrant(root, "default", e.image, Options{Yes: true}, io.Discard); err != nil || !res.Reconnected || res.Container.ID != before {
		t.Fatalf("remove apply %+v %v", res, err)
	}
	if got, _ := e.identity(before); got == mac3 {
		t.Fatalf("MAC %s kept after removing mac_address", got)
	}
	if plan, err = PlanApplyGrant(root, "default", e.image); err != nil || plan.Pending() {
		t.Fatalf("after removal %+v %v", plan, err)
	}
	if a := Evaluate(root, "default", e.image); a.GrantApply {
		t.Fatalf("drift after removal: %+v", a.Findings)
	}
	e.identityGrant(root, fmt.Sprintf("mac_address = %q\nhostname = %q\n", mac1, host))
	if _, err = ApplyGrant(root, "default", e.image, Options{Yes: true}, io.Discard); err != nil {
		t.Fatal(err)
	}
	e.requireIdentity("mac_address set again", before, mac1, host)

	// 4. A second workspace with the same MAC is refused.
	root2 := filepath.Join(e.tmp, "ws2")
	if err := os.MkdirAll(root2, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		id2 := workspace.ID(root2, "default")
		_ = RemoveWorkspace(id2, io.Discard, nil)
		if infos, err := ListWorkspace(id2); err == nil {
			for _, c := range infos {
				_, _ = runDocker("rm", "-f", c.ID)
			}
		}
	})
	path2 := grants.FilePath(root2, "default")
	if err := os.WriteFile(path2, []byte(fmt.Sprintf("workspace = %q\nmac_address = %q\n", root2, mac1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Ensure(root2, "default", e.image, io.Discard); err == nil || !strings.Contains(err.Error(), "already used by container "+c.Name) {
		t.Fatalf("duplicate MAC: %v", err)
	}
	if infos, _ := ListWorkspace(workspace.ID(root2, "default")); len(infos) != 0 {
		t.Fatalf("duplicate created %d containers", len(infos))
	}
	t.Logf("duplicate refused")

	// 5. Failure paths through an Engine API proxy.
	p := e.engineProxy()
	p.fail.Store(1)
	e.identityGrant(root, fmt.Sprintf("mac_address = %q\nhostname = %q\n", mac2, host))
	if _, err = ApplyGrant(root, "default", e.image, Options{Yes: true}, io.Discard); err == nil || !strings.Contains(err.Error(), "previous MAC address was restored") {
		t.Fatalf("injected connect failure: %v", err)
	}
	t.Logf("connect failure: %v", err)
	e.requireIdentity("restored after connect failure", before, mac1, host)
	e.requireNetwork("restored after connect failure", before)

	p.fail.Store(2)
	if _, err = ApplyGrant(root, "default", e.image, Options{Yes: true}, io.Discard); err == nil || !strings.Contains(err.Error(), "also failed") {
		t.Fatalf("double failure: %v", err)
	}
	t.Logf("double failure: %v", err)
	a := Evaluate(root, "default", e.image)
	if !strings.Contains(findingsText(a), "not connected to network bridge") || a.Blocked {
		t.Fatalf("detached container not reported: %+v", a.Findings)
	}
	detached, _ := inspectByNameOrID(before)
	if n := MACNotes(*detached); len(n) != 1 || n[0] != "network-detached" {
		t.Fatalf("notes %v", n)
	}
	if res, err = ApplyGrant(root, "default", e.image, Options{Yes: true}, io.Discard); err != nil || !res.Reconnected {
		t.Fatalf("repair %+v %v", res, err)
	}
	e.requireIdentity("repaired", before, mac2, host)
	e.requireNetwork("repaired", before)

	// The daemon ignores the MAC (request at v1.44): read-back catches it,
	// the old MAC is restored and the change is applied by replacement.
	p.downgrade.Store(1)
	e.identityGrant(root, fmt.Sprintf("mac_address = %q\nhostname = %q\n", mac3, host))
	out.Reset()
	res, err = ApplyGrant(root, "default", e.image, Options{Yes: true}, &out)
	if err != nil || !res.Replaced || res.Container.ID == before {
		t.Fatalf("ignored MAC fallback %+v %v\n%s", res, err, out.String())
	}
	t.Logf("ignored MAC fallback:\n%s", out.String())
	c = res.Container
	if !c.Running() {
		if c, _, err = Ensure(root, "default", e.image, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	e.requireIdentity("replaced after ignored MAC", c.ID, mac3, host)
	e.requireMarkers("replaced after ignored MAC", c.ID, false)

	// 6. Kept across grant apply replacement, reset and upgrade.
	mount := e.mountDir("mac-mount")
	e.identityGrant(root, fmt.Sprintf("mac_address = %q\nhostname = %q\n", mac1, host), mount)
	plan, err = PlanApplyGrant(root, "default", e.image)
	if err != nil || plan.InPlace() || strings.Join(plan.Actions, ", ") != "1 mount added, mac_address "+mac1 {
		t.Fatalf("mixed plan %+v %v", plan, err)
	}
	if res, err = ApplyGrant(root, "default", e.image, Options{Yes: true}, io.Discard); err != nil || !res.Replaced {
		t.Fatalf("replace %+v %v", res, err)
	}
	c = res.Container
	e.requireIdentity("grant apply replacement", c.ID, mac1, host)
	e.requireNetwork("grant apply replacement", c.ID)

	if c, err = Reset(root, "default", e.image, Options{Yes: true}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !c.Running() {
		if c, _, err = Ensure(root, "default", e.image, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	e.requireIdentity("reset", c.ID, mac1, host)

	// An unversioned image with another ID makes upgrade create a new
	// system environment from it.
	next := "abx-mac-test-upgrade-" + strings.TrimPrefix(e.prefix, "abx-replace-test-") + ":latest"
	buildImage(t, next, e.image)
	e.images = append(e.images, next)
	out.Reset()
	up, err := Upgrade(root, "default", next, Options{Yes: true}, &out)
	if err != nil {
		t.Fatalf("upgrade: %v\n%s", err, out.String())
	}
	if up.ID == c.ID {
		t.Fatal("upgrade kept the container")
	}
	if !up.Running() {
		if up, _, err = Ensure(root, "default", next, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	e.requireIdentity("upgrade", up.ID, mac1, host)
}

// buildImage tags a copy of base with an extra label: same content,
// another image ID.
func buildImage(t *testing.T, tag, base string) {
	t.Helper()
	cmd := exec.Command(dockerBin, "build", "-q", "-t", tag, "-")
	// Clear the release labels: a copy of a published eE-rN image would
	// otherwise claim that version without its environment manifest.
	cmd.Stdin = strings.NewReader("FROM " + base + "\nLABEL abx-mac-test-upgrade=1 " + release.LabelEpoch + "= " + release.LabelRevision + "=\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("docker build: %v\n%s", err, out)
	}
}
