//go:build darwin || linux

package container

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

const (
	testMAC  = "02:00:00:00:00:01"
	testMAC2 = "02:00:00:00:00:02"
)

// noOtherMACs isolates conflict checks from other workspaces.
func noOtherMACs(t *testing.T) {
	t.Helper()
	oldList, oldDeclared := listManaged, declaredMACs
	listManaged = func() ([]Info, error) { return nil, nil }
	declaredMACs = func() ([]grants.DeclaredMAC, error) { return nil, nil }
	t.Cleanup(func() { listManaged, declaredMACs = oldList, oldDeclared })
}

// stubInPlace makes the in-place path available and records reconnects.
func stubInPlace(t *testing.T, reconnect func(Info, string, io.Writer) (*Info, error)) *[]string {
	t.Helper()
	oldUnsupported, oldReconnect := inPlaceUnsupported, macReconnect
	var calls []string
	inPlaceUnsupported = func() string { return "" }
	macReconnect = func(c Info, mac string, w io.Writer) (*Info, error) {
		calls = append(calls, c.ID+" "+mac)
		if reconnect != nil {
			return reconnect(c, mac, w)
		}
		after := c
		return &after, nil
	}
	t.Cleanup(func() { inPlaceUnsupported, macReconnect = oldUnsupported, oldReconnect })
	return &calls
}

// setContainerMAC rewrites the fake inspect output of cid.
func setContainerMAC(t *testing.T, cid string, networks map[string]string) {
	t.Helper()
	path := filepath.Join(filepath.Dir(dockerBin), "json", cid)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc []map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	nets := map[string]any{}
	for name, mac := range networks {
		nets[name] = map[string]any{"NetworkID": name + "-id", "MacAddress": mac}
	}
	doc[0]["NetworkSettings"] = map[string]any{"Networks": nets}
	data, _ = json.Marshal(doc)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func createCall(t *testing.T) string {
	t.Helper()
	create := ""
	for _, line := range strings.Split(readCalls(t), "\n") {
		if strings.HasPrefix(line, "create ") {
			create = line
		}
	}
	return create
}

// identityFixture creates a workspace whose grant sets mac_address and
// hostname before the first create.
func identityFixture(t *testing.T, body string) (string, string, *Info) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	noOtherMACs(t)
	root := t.TempDir()
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	writeGrantFile(t, root, body)
	c, _, err := Ensure(root, "default", "img:tag", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return root, id, c
}

func TestCreateAppliesMACAndHostname(t *testing.T) {
	root, _, c := identityFixture(t, "mac_address = \"02-00-00-00-00-01\"\nhostname = \"Lic-Host\"\n")
	create := createCall(t)
	if !strings.Contains(create, "--mac-address "+testMAC+" ") || !strings.Contains(create, "--hostname lic-host ") || strings.Contains(create, "managed-") {
		t.Fatalf("create args:\n%s", create)
	}
	if c.Hostname != "lic-host" || c.MACs["bridge"] != testMAC {
		t.Fatalf("container %+v", c)
	}
	snap, err := grants.ReadSnapshot(c.RunDir())
	if err != nil || snap.MACAddress != testMAC || snap.Hostname != "lic-host" {
		t.Fatalf("snapshot %+v, %v", snap, err)
	}
	a := Evaluate(root, "default", "img:tag")
	if a.GrantApply || a.Blocked || strings.Contains(findingsText(a), "hostname") {
		t.Fatalf("fresh container with identity reports drift: %+v", a.Findings)
	}
	if n := HostnameNotes(*c); len(n) != 0 {
		t.Fatalf("hostname notes %v", n)
	}
	if n := MACNotes(*c); len(n) != 0 {
		t.Fatalf("mac notes %v", n)
	}
	// A stopped container that ran before reports no MAC; the recorded
	// request stands in.
	stopped := *c
	stopped.State = "exited"
	stopped.MACs = map[string]string{"bridge": ""}
	if d := identityDrift(stopped, grants.Grant{MACAddress: testMAC}); len(d) != 0 {
		t.Fatalf("stopped container drift %v", d)
	}
}

func TestCreateRejectsDuplicateMAC(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := t.TempDir()
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	writeGrantFile(t, root, "mac_address = \""+testMAC+"\"\n")
	oldList, oldDeclared := listManaged, declaredMACs
	t.Cleanup(func() { listManaged, declaredMACs = oldList, oldDeclared })
	declaredMACs = func() ([]grants.DeclaredMAC, error) { return nil, nil }
	listManaged = func() ([]Info, error) {
		return []Info{{Name: "other-123", State: "running", Labels: map[string]string{LabelWorkspaceID: "other", LabelWorkspace: "/other"}, MACs: map[string]string{"bridge": testMAC}}}, nil
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err == nil || !strings.Contains(err.Error(), "already used by container other-123") {
		t.Fatalf("duplicate MAC accepted: %v", err)
	}
	listManaged = func() ([]Info, error) { return nil, nil }
	declaredMACs = func() ([]grants.DeclaredMAC, error) {
		return []grants.DeclaredMAC{{Path: "/cfg/other.toml", Workspace: "/other", Profile: "default", MAC: testMAC}, {Path: "/cfg/self.toml", Workspace: root, Profile: "default", MAC: testMAC}}, nil
	}
	if err := checkMACConflict(id, testMAC); err == nil || !strings.Contains(err.Error(), "/cfg/other.toml") {
		t.Fatalf("declared duplicate accepted: %v", err)
	}
	declaredMACs = func() ([]grants.DeclaredMAC, error) {
		return []grants.DeclaredMAC{{Path: "/cfg/self.toml", Workspace: root, Profile: "default", MAC: testMAC}}, nil
	}
	if err := checkMACConflict(id, testMAC); err != nil {
		t.Fatalf("own grant counted as duplicate: %v", err)
	}
	// A stopped container of another workspace keeps its recorded MAC.
	declaredMACs = func() ([]grants.DeclaredMAC, error) { return nil, nil }
	other := Info{Name: "stopped-1", State: "exited", Labels: map[string]string{LabelWorkspaceID: strings.Repeat("ab", 32), LabelRunSerial: "1"}, MACs: map[string]string{"bridge": ""}}
	if err := os.MkdirAll(other.RunDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := grants.WriteSnapshot(other.RunDir(), grants.Grant{MACAddress: testMAC2}); err != nil {
		t.Fatal(err)
	}
	listManaged = func() ([]Info, error) { return []Info{other}, nil }
	if err := checkMACConflict(id, testMAC2); err == nil || !strings.Contains(err.Error(), "stopped-1") {
		t.Fatalf("stopped duplicate accepted: %v", err)
	}
	if err := checkMACConflict(id, testMAC); err != nil {
		t.Fatalf("distinct MAC refused: %v", err)
	}
}

// Only mac_address changed: the network is reconnected in place, the
// container and its writable layer are kept.
func TestApplyGrantMACOnlyInPlace(t *testing.T) {
	root, _, old := identityFixture(t, "")
	calls := stubInPlace(t, nil)
	writeGrantFile(t, root, "mac_address = \""+testMAC+"\"\n")
	a := Evaluate(root, "default", "img:tag")
	if !a.GrantApply || !strings.Contains(findingsText(a), "reconnects the network in place") {
		t.Fatalf("MAC drift not reported: %+v", a.Findings)
	}
	if n := MACNotes(*old); len(n) != 1 || n[0] != "stale-mac" {
		t.Fatalf("mac notes %v", n)
	}
	plan, err := PlanApplyGrant(root, "default", "img:tag")
	if err != nil || !plan.InPlace() || len(plan.Actions) != 1 || plan.Actions[0] != "mac_address "+testMAC {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	if len(plan.Prompts) != 1 || plan.Prompts[0].Kind != "reconnect" || !strings.Contains(plan.Prompts[0].Text(), "IP address may change") {
		t.Fatalf("prompts %+v", plan.Prompts)
	}
	// Non-interactive without --yes: refused before reconnecting.
	var need *ConfirmationRequiredError
	if _, err := ApplyGrant(root, "default", "img:tag", Options{}, io.Discard); !errors.As(err, &need) || len(*calls) != 0 {
		t.Fatalf("unconfirmed in-place apply: %v %v", err, *calls)
	}
	clearCalls(t)
	res, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard)
	if err != nil || !res.Reconnected || res.Replaced || res.Container.ID != old.ID {
		t.Fatalf("in-place apply %+v, %v", res, err)
	}
	if len(*calls) != 1 || (*calls)[0] != old.ID+" "+testMAC || strings.Contains(readCalls(t), "create ") || strings.Contains(readCalls(t), "commit ") {
		t.Fatalf("reconnects %v\n%s", *calls, readCalls(t))
	}
	// A stopped container is reconnected without a prompt.
	if err := Stop(old.ID); err != nil {
		t.Fatal(err)
	}
	plan, err = PlanApplyGrant(root, "default", "img:tag")
	if err != nil || !plan.InPlace() || len(plan.Prompts) != 0 {
		t.Fatalf("stopped plan %+v, %v", plan, err)
	}
}

// mac_address and a mount changed: one replacement, the new container is
// created with the new MAC.
func TestApplyGrantMACAndMountReplaces(t *testing.T) {
	root, _, old := identityFixture(t, "")
	calls := stubInPlace(t, nil)
	writeGrantFile(t, root, "mac_address = \""+testMAC+"\"\n"+mountGrant(canonicalTempDir(t)))
	plan, err := PlanApplyGrant(root, "default", "img:tag")
	if err != nil || plan.InPlace() || strings.Join(plan.Actions, ", ") != "1 mount added, mac_address "+testMAC {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	clearCalls(t)
	res, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard)
	if err != nil || !res.Replaced || res.Container.ID == old.ID || len(*calls) != 0 {
		t.Fatalf("apply %+v, %v, reconnects %v", res, err, *calls)
	}
	if create := createCall(t); !strings.Contains(create, "--mac-address "+testMAC) {
		t.Fatalf("new container lacks the MAC:\n%s", create)
	}
	if res.Container.MACs["bridge"] != testMAC {
		t.Fatalf("new container %+v", res.Container)
	}
	if a := Evaluate(root, "default", "img:tag"); a.GrantApply {
		t.Fatalf("drift after replacement: %+v", a.Findings)
	}
}

// Without a usable Engine API endpoint the change falls back to replacing
// the container, and the plan says so.
func TestApplyGrantMACFallsBackToReplacement(t *testing.T) {
	root, _, old := identityFixture(t, "")
	stubInPlace(t, nil)
	inPlaceUnsupported = func() string { return "only a local unix socket Docker endpoint is supported (endpoint ssh://host)" }
	writeGrantFile(t, root, "mac_address = \""+testMAC+"\"\n")
	plan, err := PlanApplyGrant(root, "default", "img:tag")
	if err != nil || plan.InPlace() || len(plan.Actions) != 2 || !strings.HasPrefix(plan.Actions[1], inPlaceFallback+": only a local unix socket") {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	if len(plan.Prompts) == 0 || plan.Prompts[len(plan.Prompts)-1].Kind != "save-container" {
		t.Fatalf("replacement prompt missing: %+v", plan.Prompts)
	}
	res, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard)
	if err != nil || !res.Replaced || res.Container.ID == old.ID || res.Container.MACs["bridge"] != testMAC {
		t.Fatalf("apply %+v, %v", res, err)
	}
}

// A daemon that ignores the MAC on connect (verified by reading it back)
// is restored and the change is applied by replacement.
func TestApplyGrantMACIgnoredReplaces(t *testing.T) {
	root, _, old := identityFixture(t, "")
	calls := stubInPlace(t, func(Info, string, io.Writer) (*Info, error) {
		return nil, fmt.Errorf("%w (requested %s, Docker reports 7a:00:00:00:00:01); the previous MAC address was restored", errMACIgnored, testMAC)
	})
	writeGrantFile(t, root, "mac_address = \""+testMAC+"\"\n")
	var out strings.Builder
	res, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, &out)
	if err != nil || !res.Replaced || res.Container.ID == old.ID || len(*calls) != 1 {
		t.Fatalf("apply %+v, %v\n%s", res, err, out.String())
	}
	if !strings.Contains(out.String(), "needs a new container") || !strings.Contains(createCall(t), "--mac-address "+testMAC) {
		t.Fatalf("output:\n%s\ncreate: %s", out.String(), createCall(t))
	}
	// Other reconnect failures are reported, not replaced.
	root2, _, _ := identityFixture(t, "")
	stubInPlace(t, func(Info, string, io.Writer) (*Info, error) { return nil, errors.New("connect refused") })
	writeGrantFile(t, root2, "mac_address = \""+testMAC2+"\"\n")
	if _, err := ApplyGrant(root2, "default", "img:tag", Options{Yes: true}, io.Discard); err == nil || !strings.Contains(err.Error(), "connect refused") {
		t.Fatalf("reconnect failure: %v", err)
	}
}

// Removing mac_address reconnects without a MAC once; afterwards nothing
// is reported, whatever Docker assigned.
func TestApplyGrantMACRemoved(t *testing.T) {
	root, _, c := identityFixture(t, "mac_address = \""+testMAC+"\"\n")
	calls := stubInPlace(t, func(c Info, mac string, _ io.Writer) (*Info, error) {
		if err := grants.RecordSnapshotMAC(c.RunDir(), mac); err != nil {
			return nil, err
		}
		after := c
		return &after, nil
	})
	writeGrantFile(t, root, "")
	if a := Evaluate(root, "default", "img:tag"); a.GrantApply {
		t.Fatalf("removed key reported as drift: %+v", a.Findings)
	}
	plan, err := PlanApplyGrant(root, "default", "img:tag")
	if err != nil || !plan.InPlace() || plan.Actions[0] != "mac_address removed (Docker assigns an address)" {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	if _, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard); err != nil || len(*calls) != 1 || (*calls)[0] != c.ID+" " {
		t.Fatalf("apply %v, %v", err, *calls)
	}
	setContainerMAC(t, c.ID, map[string]string{"bridge": "7a:11:22:33:44:55"})
	plan, err = PlanApplyGrant(root, "default", "img:tag")
	if err != nil || plan.Pending() {
		t.Fatalf("second plan %+v, %v", plan, err)
	}
}

// A container left without its network is reported and reconnected.
func TestApplyGrantReconnectsDetachedNetwork(t *testing.T) {
	root, _, c := identityFixture(t, "")
	calls := stubInPlace(t, nil)
	setContainerMAC(t, c.ID, map[string]string{})
	a := Evaluate(root, "default", "img:tag")
	if !a.GrantApply || !strings.Contains(findingsText(a), "not connected to network bridge") {
		t.Fatalf("detached network not reported: %+v", a.Findings)
	}
	cur, _ := inspectByNameOrID(c.ID)
	if n := MACNotes(*cur); len(n) != 1 || n[0] != "network-detached" {
		t.Fatalf("notes %v", n)
	}
	plan, err := PlanApplyGrant(root, "default", "img:tag")
	if err != nil || !plan.InPlace() || plan.Actions[0] != "reconnect network bridge" {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	if _, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard); err != nil || len(*calls) != 1 {
		t.Fatalf("apply %v %v", err, *calls)
	}
}

// hostname changes go through the digest and replace the container.
func TestApplyGrantHostnameReplaces(t *testing.T) {
	root, _, old := identityFixture(t, "")
	if n := HostnameNotes(*old); len(n) != 0 {
		t.Fatalf("derived hostname notes %v", n)
	}
	for _, step := range []struct{ body, action, host string }{
		{"hostname = \"lic-host\"\n", "hostname lic-host", "lic-host"},
		{"hostname = \"other.example\"\n", "hostname other.example", "other.example"},
		{"", "hostname override removed", workspace.Hostname(root, "default")},
	} {
		writeGrantFile(t, root, step.body)
		if GrantNotes(*old)[0] != "stale-grant" {
			t.Fatalf("%q: not stale", step.body)
		}
		plan, err := PlanApplyGrant(root, "default", "img:tag")
		if err != nil || plan.InPlace() || strings.Join(plan.Actions, ", ") != step.action {
			t.Fatalf("%q: plan %+v, %v", step.body, plan, err)
		}
		res, err := ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard)
		if err != nil || !res.Replaced || res.Container.Hostname != step.host {
			t.Fatalf("%q: apply %+v, %v", step.body, res, err)
		}
		if n := HostnameNotes(*res.Container); len(n) != 0 {
			t.Fatalf("%q: hostname notes %v", step.body, n)
		}
		old = res.Container
	}
}

func TestHostnameNotesUseEffectiveHostname(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	c := Info{Hostname: "lic-host", Labels: map[string]string{LabelWorkspace: root, LabelProfile: "default"}}
	if n := HostnameNotes(c); len(n) != 1 {
		t.Fatalf("override without grant: %v", n)
	}
	writeGrantFile(t, root, "hostname = \"lic-host\"\n")
	if n := HostnameNotes(c); len(n) != 0 {
		t.Fatalf("override in grant: %v", n)
	}
	// A different override is the digest's business (stale-grant).
	c.Hostname = workspace.Hostname(root, "default")
	if n := HostnameNotes(c); len(n) != 0 {
		t.Fatalf("pending override: %v", n)
	}
}

func TestProxyAttachmentAcceptsStoppedReconnect(t *testing.T) {
	topo := proxyTopology{InternalID: "internal"}
	c := Info{State: "exited", Labels: map[string]string{LabelProxyTopology: topo.Digest()}, Networks: map[string]string{proxyName: ""}}
	if err := checkProxyAttachment(c, topo); err != nil {
		t.Fatalf("stopped reconnect rejected: %v", err)
	}
	c.State = "running"
	if err := checkProxyAttachment(c, topo); err == nil {
		t.Fatal("running container without network ID accepted")
	}
}

// fakeEngine serves the Engine API subset over a unix socket and applies
// connects to the fake docker inspect output.
type fakeEngine struct {
	t        *testing.T
	version  string
	ignore   bool // accept connect but drop the MAC
	fail     int  // fail this many connects
	mu       sync.Mutex
	paths    []string
	connects []string
}

func (f *fakeEngine) serve(t *testing.T) {
	dir, err := os.MkdirTemp("", "abx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(f.handle)}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	old := dockerEndpoint
	dockerEndpoint = func() (string, error) { return "unix://" + sock, nil }
	t.Cleanup(func() { dockerEndpoint = old })
}

func (f *fakeEngine) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	if r.URL.Path == "/version" {
		fmt.Fprintf(w, `{"ApiVersion":%q}`, f.version)
		return
	}
	var body struct {
		Container      string
		EndpointConfig struct{ MacAddress string }
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.connects = append(f.connects, body.EndpointConfig.MacAddress)
	if f.fail > 0 {
		f.fail--
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"message":"connect exploded"}`)
		return
	}
	mac := body.EndpointConfig.MacAddress
	if f.ignore || mac == "" {
		mac = "7a:00:00:00:00:99"
	}
	network := strings.TrimSuffix(r.URL.Path[strings.Index(r.URL.Path, "/networks/")+len("/networks/"):], "/connect")
	setContainerMAC(f.t, body.Container, map[string]string{network: mac})
}

func TestReconnectNetworkReadsBack(t *testing.T) {
	_, _, c := identityFixture(t, "mac_address = \""+testMAC+"\"\n")
	f := &fakeEngine{t: t, version: "1.56"}
	f.serve(t)
	clearCalls(t)
	after, err := reconnectNetwork(*c, testMAC2, io.Discard)
	if err != nil || after.MACs["bridge"] != testMAC2 || after.ID != c.ID {
		t.Fatalf("reconnect %+v, %v", after, err)
	}
	if !strings.Contains(readCalls(t), "network disconnect bridge "+c.ID) {
		t.Fatalf("calls:\n%s", readCalls(t))
	}
	if strings.Join(f.paths, ",") != "GET /version,POST /v1.56/networks/bridge/connect" {
		t.Fatalf("requests %v", f.paths)
	}
	if snap, _ := grants.ReadSnapshot(c.RunDir()); snap.MACAddress != testMAC2 {
		t.Fatalf("recorded MAC %q", snap.MACAddress)
	}

	// The daemon ignores the MAC: the previous one is restored.
	f.ignore = true
	f.connects = nil
	cur, _ := inspectByNameOrID(c.ID)
	_, err = reconnectNetwork(*cur, testMAC, io.Discard)
	if !errors.Is(err, errMACIgnored) || !strings.Contains(err.Error(), "previous MAC address was restored") {
		t.Fatalf("ignored MAC: %v", err)
	}
	if strings.Join(f.connects, ",") != testMAC+","+testMAC2 {
		t.Fatalf("connects %v", f.connects)
	}
	if snap, _ := grants.ReadSnapshot(c.RunDir()); snap.MACAddress != testMAC2 {
		t.Fatalf("failed reconnect changed the record: %q", snap.MACAddress)
	}

	// Connect and restore both fail: the container is left detached.
	f.ignore, f.fail = false, 2
	cur, _ = inspectByNameOrID(c.ID)
	_, err = reconnectNetwork(*cur, testMAC, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "restoring the previous MAC address also failed") || !strings.Contains(err.Error(), "agentbox grant apply") {
		t.Fatalf("double failure: %v", err)
	}
	cur, _ = inspectByNameOrID(c.ID)
	if networkAttached(*cur) {
		t.Fatal("container still attached")
	}
	if d := identityDrift(*cur, grants.Grant{}); len(d) != 1 || !strings.Contains(d[0], "not connected") {
		t.Fatalf("drift %v", d)
	}

	// An old daemon API is refused before anything changes.
	old := &fakeEngine{t: t, version: "1.53"}
	old.serve(t)
	clearCalls(t)
	if _, err := reconnectNetwork(*cur, testMAC, io.Discard); !errors.Is(err, errMACIgnored) || strings.Contains(readCalls(t), "network") || len(old.connects) != 0 {
		t.Fatalf("old API: %v\n%s", err, readCalls(t))
	}
}

func TestReconnectProxyReinjectsRoute(t *testing.T) {
	_, _, c := identityFixture(t, "")
	f := &fakeEngine{t: t, version: "1.56"}
	f.serve(t)
	proxied := *c
	proxied.Labels = map[string]string{}
	for k, v := range c.Labels {
		proxied.Labels[k] = v
	}
	proxied.Labels[LabelNetwork] = "proxy"
	proxied.Networks = map[string]string{proxyName: "internal"}
	proxied.MACs = map[string]string{proxyName: "7a:00:00:00:00:01"}
	marker := filepath.Join(c.RunDir(), "proxy-route")
	if err := os.WriteFile(marker, []byte(c.StartedAt), 0o600); err != nil {
		t.Fatal(err)
	}
	oldReinject := reinjectProxyRoute
	t.Cleanup(func() { reinjectProxyRoute = oldReinject })
	var reinjected []string
	reinjectProxyRoute = func(c Info, _ io.Writer) error {
		reinjected = append(reinjected, c.ID)
		return nil
	}
	after, err := reconnectNetwork(proxied, testMAC, io.Discard)
	if err != nil || after.MACs[proxyName] != testMAC {
		t.Fatalf("reconnect %+v, %v", after, err)
	}
	if len(f.paths) < 2 || f.paths[1] != "POST /v1.56/networks/"+proxyName+"/connect" {
		t.Fatalf("requests %v", f.paths)
	}
	if len(reinjected) != 1 || reinjected[0] != c.ID {
		t.Fatalf("proxy route re-injected %v", reinjected)
	}
	// The default reinjection removes the marker before starting.
	reinjectProxyRoute = oldReinject
	if err := os.WriteFile(marker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = reinjectProxyRoute(Info{ID: "missing", Labels: c.Labels}, io.Discard)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("marker kept: %v", err)
	}
}

func TestEngineAPIVersion(t *testing.T) {
	for in, ok := range map[string]bool{"1.56": true, "1.54": true, "1.53": false, "1.44": false, "2.0": true} {
		v, err := parseAPIVersion(in)
		if err != nil || (&engineClient{version: v}).supportsMACConnect() != ok {
			t.Errorf("%s: %v %v", in, v, err)
		}
	}
	for _, in := range []string{"", "1", "x.y", "1.-1"} {
		if _, err := parseAPIVersion(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
	old := dockerEndpoint
	t.Cleanup(func() { dockerEndpoint = old })
	for _, ep := range []string{"tcp://127.0.0.1:2375", "ssh://user@host", "npipe:////./pipe/docker_engine", "unix://relative"} {
		dockerEndpoint = func() (string, error) { return ep, nil }
		if _, err := newEngineClient(); !errors.Is(err, errEngineEndpoint) {
			t.Errorf("%s: %v", ep, err)
		}
	}
}
