//go:build darwin || linux

package container

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/KeithCoreDumped/agentbox/internal/envstate"
	"github.com/KeithCoreDumped/agentbox/internal/envver"
	"github.com/KeithCoreDumped/agentbox/internal/fsbaseline"
	"github.com/KeithCoreDumped/agentbox/internal/fslock"
	"github.com/KeithCoreDumped/agentbox/internal/grants"
	"github.com/KeithCoreDumped/agentbox/internal/homes"
	"github.com/KeithCoreDumped/agentbox/internal/hostinput"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"github.com/KeithCoreDumped/agentbox/internal/pkgcfg"
	"github.com/KeithCoreDumped/agentbox/internal/platform"
	"github.com/KeithCoreDumped/agentbox/internal/tools"

	"github.com/KeithCoreDumped/agentbox/internal/release"
	"github.com/KeithCoreDumped/agentbox/internal/workspace"
)

// fakeDocker installs a stub `docker` script for the duration of the test.
func fakeDocker(t *testing.T, script string) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	oldRefresh := refreshRunTools
	refreshRunTools = func(Info, bool, ...*hostinput.Reader) (map[string]tools.Entry, pkgcfg.Report, error) {
		return nil, pkgcfg.Report{}, nil
	}
	oldPrepare := prepareStartTools
	prepareStartTools = func(*Info, string) error { return nil }
	// Inspect fixtures name host paths that do not exist here.
	oldStat := statBindSource
	statBindSource = func(string) (fs.FileInfo, error) { return nil, nil }
	// Model a host with the NVIDIA driver so gpu = true passes the preflight.
	oldGPUDriver := readGPUDriver
	readGPUDriver = func() (string, error) { return "fixture driver", nil }
	oldDXG := dxgDevice
	dxgDevice = filepath.Join(t.TempDir(), "no-dxg")
	oldEstimate, oldTmpHelper, oldTmpExec := estimateReplacement, tmpHelper, tmpExec
	estimateReplacement = func(_ Info, _ string, tmpInCommit bool) (ReplacementEstimate, error) {
		return ReplacementEstimate{Free: 1 << 30, TmpUnknown: tmpInCommit}, nil
	}
	tmpHelper = func(Info, string, string, string) (string, func(), error) {
		return GuestExecBin, func() {}, nil
	}
	tmpExec = func(_ context.Context, _ Info, _, _ string, in io.Reader, _ io.Writer) (transferStats, error) {
		if in != nil {
			_, err := io.Copy(io.Discard, in)
			return transferStats{}, err
		}
		return transferStats{}, nil
	}
	t.Cleanup(func() { estimateReplacement, tmpHelper, tmpExec = oldEstimate, oldTmpHelper, oldTmpExec })
	// Stub images have no helper that describes files: no baseline is
	// recorded and every replacement commits unless a test installs one.
	oldDescribe := describePaths
	describePaths = func(context.Context, Info, string, []string) ([]fsbaseline.Entry, error) {
		return nil, fmt.Errorf("fixture helper cannot describe files")
	}
	t.Cleanup(func() { describePaths = oldDescribe })
	// The docker save/load round trip of flattening is covered by
	// internal/flatten and the local Docker validation; stubbed here.
	oldFlatten := flattenImage
	var flattenMu sync.Mutex
	flattenN := 0
	flattenImage = func(commitID string, base []string, tag string, labels map[string]string, transfer snapshotTransfer) (string, error) {
		flattenMu.Lock()
		defer flattenMu.Unlock()
		flattenN++
		if dockerBin != "" {
			f, err := os.OpenFile(filepath.Join(filepath.Dir(dockerBin), "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			if err == nil {
				fmt.Fprintf(f, "flatten %s base=%d tag=%s exclude-tmp=%v\n", commitID, len(base), tag, transfer.excludeTmp)
				f.Close()
			}
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(dockerBin), "fail-flatten")); err == nil {
			return "", fmt.Errorf("flatten interrupted")
		}
		return fmt.Sprintf("sha256:flat%d", flattenN), nil
	}
	t.Cleanup(func() {
		refreshRunTools = oldRefresh
		prepareStartTools = oldPrepare
		statBindSource = oldStat
		readGPUDriver = oldGPUDriver
		dxgDevice = oldDXG
		flattenImage = oldFlatten
	})
	t.Helper()
	// Most existing stubs model this build's managed containers. Explicit
	// discovery-scope negative tests install their raw output after this helper.
	if isolatedDiscovery {
		script = strings.ReplaceAll(script, "agentbox-homes-v1", homes.VolumeName)
		script = strings.ReplaceAll(script, `"Labels":{`, `"Labels":{"agentbox.home-volume":"`+homes.VolumeName+`",`)
	}
	path := filepath.Join(t.TempDir(), "docker")
	script = strings.Replace(script, "#!/bin/sh", "#!/bin/sh\nif [ \"$1\" = info ] && [ \"$3\" = '{{json .SecurityOptions}}' ]; then printf '[]\\n'; exit 0; fi\nif [ \"$1\" = image ] && [ \"$4\" = '{{.Architecture}}' ]; then echo "+runtime.GOARCH+"; exit 0; fi", 1)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := dockerBin
	dockerBin = path
	oldCU := containerUser
	containerUser = func() (string, error) { return fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), nil }
	t.Cleanup(func() { containerUser = oldCU })
	t.Cleanup(func() { dockerBin = old })
}

// fakeReaper records spawn requests instead of exec'ing a detached
// process — os.Executable under `go test` is the test binary, and
// spawning it would recurse through the suite. The mutex keeps the
// race detector happy: real exclusion comes from the provisioning
// flock, which the detector cannot observe.
func fakeReaper(t *testing.T) *[]string {
	t.Helper()
	var mu sync.Mutex
	var spawned []string
	old := spawnReaper
	spawnReaper = func(name string, _ *os.File) error {
		mu.Lock()
		spawned = append(spawned, name)
		mu.Unlock()
		return nil
	}
	t.Cleanup(func() { spawnReaper = old })
	return &spawned
}

// Labels arrive from docker inspect as a real JSON map, so a comma inside
// a label value — legal in a workspace path — survives intact.
const inspectJSON = `[{"Id":"abc123def456","Name":"/a-b-managed-27e516e6142d","State":{"Status":"running"},"Config":{"Image":"ghcr.io/keithcoredumped/agentbox-base:dev","Labels":{"agentbox.managed":"true","agentbox.schema":"1","agentbox.workspace":"/Users/alice/src/a,b","agentbox.workspace-id":"27e516e6142d12011f7f557e9309828f2b8a7f5e8950c751a8fd2caa5166967c","agentbox.project":"a-b","agentbox.profile":"default"}}}]`

const stubDocker = `#!/bin/sh
case "$1" in
  ps)      printf 'abc123def456\n' ;;
  inspect) printf '%s\n' '` + inspectJSON + `' ;;
esac
`

func TestFindRejectsOldFormat(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeDocker(t, stubDocker)

	_, err := Find("27e516e6142d12011f7f557e9309828f2b8a7f5e8950c751a8fd2caa5166967c")
	var old *OldFormatError
	if !errors.As(err, &old) {
		t.Fatalf("Find old container = %v, want OldFormatError", err)
	}
}

func TestFindUsesEnvState(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := "/Users/alice/src/a,b"
	id := workspace.ID(root, workspace.DefaultProfile)
	name := workspace.LegacyContainerName(root, workspace.DefaultProfile) + "-g7"
	tmpl := ensureInspectTemplate(id, root)
	script := ensureStub()
	fakeDocker(t, script)
	dir := filepath.Dir(dockerBin)
	if err := os.WriteFile(filepath.Join(dir, "template.json"), []byte(tmpl), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "json"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.NewReplacer("__CID__", "abc123def456", "__NAME__", name, "__GEN__", "7", "__STATE__", "running").Replace(tmpl)
	if err := os.WriteFile(filepath.Join(dir, "json", "abc123def456"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("abc123def456\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := &envstate.File{ActiveGeneration: 7, ContainerID: "abc123def456", CompatEpoch: 1, Revision: 1}
	st.PutGeneration(7, envstate.Generation{ContainerID: "abc123def456", Name: name, CompatEpoch: 1, Revision: 1})
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	info, err := Find(id)
	if err != nil {
		t.Fatal(err)
	}
	if info == nil || info.Name != name || info.Generation() != 7 {
		t.Fatalf("Find = %+v", info)
	}
	if info.Workspace() != root {
		t.Fatalf("Workspace = %q", info.Workspace())
	}
}

func TestSessionLockBlocksExclusive(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	unlock, err := LockSession("ws1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := LockExclusive("ws1"); !errors.Is(err, ErrActiveExec) {
		t.Fatalf("exclusive while session held = %v", err)
	}
}

func TestExclusiveBlocksSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	unlock, err := LockExclusive("ws1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := LockSession("ws1"); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("session while exclusive held = %v", err)
	}
}

func TestFindNotFound(t *testing.T) {
	fakeDocker(t, "#!/bin/sh\nexit 0\n")
	info, err := Find("deadbeef")
	if err != nil || info != nil {
		t.Fatalf("Find = %v, %v; want nil, nil", info, err)
	}
}

func TestDockerFailureCarriesStderr(t *testing.T) {
	fakeDocker(t, "#!/bin/sh\necho 'Cannot connect to the Docker daemon' >&2\nexit 1\n")
	_, err := List()
	if err == nil || !strings.Contains(err.Error(), "Cannot connect") {
		t.Fatalf("err = %v", err)
	}
}

func TestDockerMissing(t *testing.T) {
	old := dockerBin
	dockerBin = filepath.Join(t.TempDir(), "no-such-docker")
	t.Cleanup(func() { dockerBin = old })
	_, err := List()
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("err = %v", err)
	}
}

// ensureStub is a stateful docker: the container appears in `ps`/`inspect`
// only after `create` ran; create/start invocations are logged to a file
// for assertion.
const homesVolumeJSON = `[{"Name":"agentbox-homes-v1","Labels":{"agentbox.managed":"true","agentbox.home-layout":"shared-volume-subpath-v1","agentbox.created-by":"agentbox"}}]`

func ensureStub() string {
	return `#!/bin/sh
dir="$(dirname "$0")"
mkdir -p "$dir/json" "$dir/names"
entry="{}"
if [ -f "$dir/entry.json" ]; then entry=$(cat "$dir/entry.json"); fi
case "$1" in
  ps)
    if [ -f "$dir/ps" ]; then cat "$dir/ps"; fi ;;
  inspect)
    first=1
    printf '['
    shift
    for target in "$@"; do
      file=""
      if [ -f "$dir/json/$target" ]; then
        file="$dir/json/$target"
      elif [ -f "$dir/names/$target" ]; then
        file="$dir/json/$(cat "$dir/names/$target")"
      fi
      if [ -z "$file" ] || [ ! -f "$file" ]; then
        echo "Error: no such object: $target" >&2
        exit 1
      fi
      [ $first -eq 1 ] || printf ','
      first=0
      # template is a JSON array; strip brackets
      tr -d '\n' < "$file" | sed 's/^\[//;s/\]$//'
    done
    printf ']\n'
    ;;
  image)
    echo "$@" >> "$dir/calls"
    if [ "$2" = ls ]; then
      # Like Docker 29, untagged images (all snapshots) need --all.
      case " $* " in *" --all "*) if [ -f "$dir/image-ls" ]; then cat "$dir/image-ls"; fi ;; esac
      exit 0
    fi
    if [ "$2" = rm ] && [ -f "$dir/rmi-dependent" ]; then
      echo "Error response from daemon: conflict: unable to delete $3 (cannot be forced) - image has dependent child images" >&2
      exit 1
    fi
    if [ "$3" = "--format" ]; then
      case "$4" in
        "{{.Id}}") echo "sha256:deadbeef" ;;
        "{{json .RootFS.Layers}}")
          # Images other than the base default to more layers above the
          # base than maxSnapshotLayers, so their commit is flattened.
          if [ -f "$dir/rootfs/$5" ]; then cat "$dir/rootfs/$5";
          elif [ "$5" = "sha256:deadbeef" ] || [ "$5" = "img:tag" ]; then echo '["sha256:l1"]'; else echo '["sha256:l1","sha256:l2","sha256:l3","sha256:l4","sha256:l5","sha256:l6"]'; fi ;;
        "{{.Parent}}") if [ -f "$dir/parent/$5" ]; then cat "$dir/parent/$5"; fi ;;
        *) if [ -n "$5" ] && [ -f "$dir/image-labels/$5" ]; then cat "$dir/image-labels/$5"; elif [ -f "$dir/image-labels.json" ]; then cat "$dir/image-labels.json"; else echo '{"io.agentbox.helper-protocol":"10","io.agentbox.compat-epoch":"1"}'; fi ;;
      esac
    fi ;;
  version)
    echo "27.1.0" ;;
  volume)
    echo "$@" >> "$dir/calls"
    if [ "$2" = "inspect" ]; then
      printf '%s\n' '` + homesVolumeJSON + `'
    fi ;;
  run)
    echo "$@" >> "$dir/calls"
    case " $* " in *" --home-stat "*) printf '%s\n' "$entry" ;; esac ;;
  create)
    echo "$@" >> "$dir/calls"
    # Labels and mounts are applied below; without python3 the container
    # would silently keep the template's and fail candidate validation.
    if ! command -v python3 >/dev/null 2>&1; then echo "fake docker create needs python3 on PATH" >&2; exit 1; fi
    name=""; gen=1; prev=""
    for a in "$@"; do
      if [ "$prev" = "--name" ]; then name="$a"; fi
      case "$a" in
        agentbox.generation=*) gen="${a#agentbox.generation=}" ;;
      esac
      prev="$a"
    done
    n=$(cat "$dir/seq" 2>/dev/null || echo 0)
    n=$((n+1))
    echo "$n" > "$dir/seq"
    cid="cid$n"
    sed -e "s|__CID__|$cid|g" -e "s|__NAME__|$name|g" -e "s|__GEN__|$gen|g" -e "s|__STATE__|created|g" \
      "$dir/template.json" > "$dir/json/$cid"
    shift
    python3 - "$dir/json/$cid" "$@" <<'PY'
import csv, json, sys
path, *args = sys.argv[1:]
with open(path) as f: doc = json.load(f)
c = doc[0]
labels = c['Config']['Labels']
mounts = [m for m in c['HostConfig']['Mounts'] if m['Type'] == 'volume']
devices, groups, requests = [], [], []
c['HostConfig']['ShmSize'] = 67108864
c['HostConfig']['IpcMode'] = 'private'
for i, arg in enumerate(args):
    if arg.startswith('--shm-size='):
        c['HostConfig']['ShmSize'] = int(arg.split('=',1)[1])
    if arg == '--gpus':
        requests.append({'Count':-1, 'Capabilities':[['gpu']]})
    if arg == '--device' and args[i+1].startswith('nvidia.com/'):
        requests.append({'Driver':'cdi', 'Count':0, 'DeviceIDs':[args[i+1]]})
    elif arg == '--device':
        devices.append({'PathOnHost':args[i+1], 'PathInContainer':args[i+1], 'CgroupPermissions':'rwm'})
    if arg == '--group-add':
        groups.append(args[i+1])
    if arg == '--label':
        key, value = args[i+1].split('=', 1)
        labels[key] = value
    if arg == '--mount':
        opts=dict(x.split('=',1) if '=' in x else (x,'true') for x in next(csv.reader([args[i+1]])))
        if opts.get('type') == 'bind':
            mounts.append({'Type':'bind','Source':opts.get('src',opts.get('source')),'Target':opts.get('dst',opts.get('target')),'ReadOnly':'readonly' in opts})
    if arg == '--hostname':
        c['Config']['Hostname'] = args[i+1]
    if arg == '--mac-address':
        c.setdefault('NetworkSettings', {})['Networks'] = {'bridge': {'NetworkID': 'bridge-id', 'MacAddress': args[i+1]}}
    if arg == '-v':
        parts = args[i+1].split(':')
        mounts.append({'Type':'bind', 'Source':parts[0], 'Target':parts[1], 'ReadOnly':len(parts)>2 and parts[2]=='ro'})
c['HostConfig']['Mounts'] = mounts
c['HostConfig']['Devices'] = devices
c['HostConfig']['DeviceRequests'] = requests
c['HostConfig']['GroupAdd'] = groups or None
# Real Docker reports Mode "z" for volumes, "" for rw binds, "ro" for ro
# binds, plus the RW flag.
def mode(m):
    if m['Type'] == 'volume': return 'z'
    return 'ro' if m.get('ReadOnly') else ''
c['Mounts'] = [{'Type':m['Type'], 'Name':m['Source'] if m['Type'] == 'volume' else '', 'Source':m['Source'], 'Destination':m['Target'], 'Mode':mode(m), 'RW':not m.get('ReadOnly')} for m in mounts]
c['Config']['Image'] = args[-3]
c['Image'] = 'sha256:deadbeef' if args[-3] in ('img:tag', 'sha256:deadbeef') else args[-3]
with open(path, 'w') as f: json.dump(doc, f)
PY
    echo "$cid" > "$dir/names/$name"
    echo "$cid" >> "$dir/ps"
    echo "$cid"
    ;;
  commit)
    echo "$@" >> "$dir/calls"
    if [ -f "$dir/fail-commit" ]; then echo "commit interrupted" >&2; exit 1; fi
    echo "sha256:snapshot1" ;;
  stop|start)
    echo "$@" >> "$dir/calls"
    target="$2"
    if [ "$1" = start ] && [ -f "$dir/fail-start-$target" ]; then msg=$(cat "$dir/fail-start-$target"); echo "${msg:-start failed: runc create failed}" >&2; exit 1; fi
    cid="$target"
    if [ ! -f "$dir/json/$target" ] && [ -f "$dir/names/$target" ]; then
      cid=$(cat "$dir/names/$target")
    fi
    if [ -f "$dir/json/$cid" ]; then
      tmp="$dir/json/$cid.tmp"
      if [ "$1" = start ]; then
        sed 's/"Status"[[:space:]]*:[[:space:]]*"[^"]*"/"Status":"running"/' "$dir/json/$cid" > "$tmp"
      else
        sed 's/"Status"[[:space:]]*:[[:space:]]*"[^"]*"/"Status":"exited"/' "$dir/json/$cid" > "$tmp"
      fi
      mv "$tmp" "$dir/json/$cid"
    fi
    ;;
  exec)
    echo "$@" >> "$dir/calls"
    case " $* " in
      *" test -e "*)
        if [ -f "$dir/exists-yes" ]; then exit 0; fi
        exit 1 ;;
    esac
    ;;
  tag)
    echo "$@" >> "$dir/calls" ;;
  diff)
    echo "$@" >> "$dir/calls"
    if [ -f "$dir/diff-$2" ]; then cat "$dir/diff-$2"; fi ;;
  rename)
    echo "$@" >> "$dir/calls"
    cid="$2"
    if [ ! -f "$dir/json/$cid" ] && [ -f "$dir/names/$cid" ]; then cid=$(cat "$dir/names/$cid"); fi
    if [ ! -f "$dir/json/$cid" ]; then echo "Error: No such container: $2" >&2; exit 1; fi
    if [ -f "$dir/fail-rename" ]; then echo "rename interrupted" >&2; exit 1; fi
    old=$(python3 - "$dir/json/$cid" "$3" <<'PY'
import json, sys
path, new = sys.argv[1:]
with open(path) as f: doc = json.load(f)
old = doc[0]['Name'].lstrip('/')
doc[0]['Name'] = '/' + new
with open(path, 'w') as f: json.dump(doc, f)
print(old)
PY
)
    rm -f "$dir/names/$old"
    echo "$cid" > "$dir/names/$3"
    ;;
  network)
    echo "$@" >> "$dir/calls"
    if [ "$2" = disconnect ]; then
      if [ -f "$dir/fail-disconnect" ]; then echo "disconnect failed" >&2; exit 1; fi
      cid="$4"
      if [ ! -f "$dir/json/$cid" ] && [ -f "$dir/names/$cid" ]; then cid=$(cat "$dir/names/$cid"); fi
      python3 - "$dir/json/$cid" "$3" <<'PY'
import json, sys
path, net = sys.argv[1:]
with open(path) as f: doc = json.load(f)
doc[0].setdefault('NetworkSettings', {}).setdefault('Networks', {}).pop(net, None)
with open(path, 'w') as f: json.dump(doc, f)
PY
    fi ;;
  rm)
    echo "$@" >> "$dir/calls"
    if [ -f "$dir/fail-rm" ]; then echo "rm interrupted" >&2; exit 1; fi
    cid="$3"
    if [ ! -f "$dir/json/$cid" ] && [ -f "$dir/names/$cid" ]; then cid=$(cat "$dir/names/$cid"); fi
    rm -f "$dir/json/$cid"
    if [ -f "$dir/ps" ]; then sed "/^$cid$/d" "$dir/ps" > "$dir/ps.tmp"; mv "$dir/ps.tmp" "$dir/ps"; fi
    ;;
esac
exit 0
`
}

func ensureInspectTemplate(id, root string) string {
	_, home, err := platform.HostUser()
	if err != nil {
		home = "/home/test"
	}
	return strings.ReplaceAll(fmt.Sprintf(`[{"Id":"__CID__","Name":"/__NAME__","State":{"Status":"__STATE__"},"Config":{"Image":"ghcr.io/keithcoredumped/agentbox-base:dev","Labels":{"agentbox.managed":"true","agentbox.schema":"2","io.agentbox.helper-protocol":"10","agentbox.generation":"__GEN__","agentbox.compat-epoch":"1","agentbox.workspace-id":"%s","agentbox.workspace":"%s","agentbox.profile":"default","agentbox.home-layout":"shared-volume-subpath-v1","agentbox.home-volume":"agentbox-homes-v1","agentbox.home-id":"%s"}},"HostConfig":{"Mounts":[{"Type":"volume","Source":"agentbox-homes-v1","Target":%q,"VolumeOptions":{"NoCopy":true,"Subpath":%q}}]},"Mounts":[{"Type":"volume","Source":"agentbox-homes-v1","Destination":%q}]}]`,
		id, root, id, home, homes.HomeRel(id), home), "agentbox-homes-v1", homes.VolumeName)
}

func startEnsureDocker(t *testing.T, id, root string) {
	t.Helper()
	fakeDocker(t, ensureStub())
	dir := filepath.Dir(dockerBin)
	if err := os.WriteFile(filepath.Join(dir, "template.json"), []byte(ensureInspectTemplate(id, root)), 0o644); err != nil {
		t.Fatal(err)
	}
	entry, _ := json.Marshal(homes.Entry{ID: id, Identity: homes.NewIdentity(root, "default", id), Home: true})
	if err := os.WriteFile(filepath.Join(dir, "entry.json"), entry, 0o644); err != nil {
		t.Fatal(err)
	}
}

const testPublishedImage = "ghcr.io/keithcoredumped/agentbox-base:dev"

func setImageVersion(t *testing.T, revision int) {
	t.Helper()
	data := fmt.Sprintf(`{"io.agentbox.helper-protocol":"10","io.agentbox.compat-epoch":"1","io.agentbox.revision":"%d"}`, revision)
	if err := os.WriteFile(filepath.Join(filepath.Dir(dockerBin), "image-labels.json"), []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func ensureInspectJSON(name, id, root string) string {
	return strings.NewReplacer("__CID__", "cid123", "__NAME__", name, "__GEN__", "1", "__STATE__", "running").Replace(ensureInspectTemplate(id, root))
}

func TestEnsureCreatesStartsAndReuses(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	name := workspace.ContainerName(root, "default")
	startEnsureDocker(t, id, root)
	hostUser, hostHome, err := platform.HostUser()
	if err != nil {
		t.Fatal(err)
	}

	c, created, err := Ensure(root, "default", "ghcr.io/keithcoredumped/agentbox-base:dev", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !created || c.Name != name {
		t.Fatalf("Ensure = %v, created=%v; want %s, true", c, created, name)
	}

	calls, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	create := ""
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "create ") {
			create = line
		}
	}
	for _, want := range []string{
		"--init",
		"--label agentbox.workspace-id=" + id,
		"--mount type=bind,src=" + root + ",dst=" + root + " ",
		"--label agentbox.run-layout=2",
		"--mount type=bind,src=" + paths.RunRWDir(paths.WorkspaceRunDir(id[:12], 1)) + ",dst=" + paths.GuestRunDir + " ",
		"--mount type=bind,src=" + paths.RunRODir(paths.WorkspaceRunDir(id[:12], 1)) + ",dst=" + paths.GuestRODir + ",readonly ",
		"--mount " + homes.CreateMountSpec(hostHome, id),
		"-e HOME=" + hostHome,
		"-e USER=" + hostUser,
		"ghcr.io/keithcoredumped/agentbox-base:dev sleep infinity",
	} {
		if !strings.Contains(create, want) {
			t.Errorf("create args missing %q:\n%s", want, create)
		}
	}
	if u, _ := containerUser(); u != "" && !strings.Contains(create, "--user "+u) {
		t.Errorf("create args missing --user %s:\n%s", u, create)
	}

	// container.json must be written into the run dir's ro/ part before create.
	meta, err := os.ReadFile(filepath.Join(paths.RunRODir(paths.WorkspaceRunDir(id[:12], 1)), "container.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(meta), `"workspaceId": "`+id+`"`) {
		t.Fatalf("container.json = %s", meta)
	}
	if !strings.Contains(string(meta), `"sudo": true`) {
		t.Fatalf("container.json missing sudo: %s", meta)
	}
	if _, err := os.Stat(filepath.Join(paths.WorkspaceRunDir(id[:12], 1), grants.SnapshotName)); err != nil {
		t.Fatalf("grants.json: %v", err)
	}
	if !strings.Contains(string(calls), "exec -u 0") || !strings.Contains(string(calls), "--ensure-user") {
		t.Errorf("create must run ensure-user:\n%s", calls)
	}

	// Second call must reuse the running container — no second create.
	c, created, err = Ensure(root, "default", "ghcr.io/keithcoredumped/agentbox-base:dev", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("second Ensure recreated the container")
	}
	calls, _ = os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if n := strings.Count(string(calls), "create "); n != 1 {
		t.Fatalf("create invoked %d times, want 1", n)
	}
}

func TestImageAuxProtocol(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
if [ "$1" = "image" ]; then
  echo '{"io.agentbox.helper-protocol":"7"}'
  exit 0
fi
exit 0
`)
	v, err := ImageAuxProtocol("img:tag")
	if err != nil || v != 7 {
		t.Fatalf("ImageAuxProtocol = %d, %v", v, err)
	}
}

func TestImageAuxProtocolUnsupported(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
if [ "$1" = "image" ]; then
  echo '{}'
  exit 0
fi
exit 0
`)
	v, err := ImageAuxProtocol("img:tag")
	if err != nil || v != 0 {
		t.Fatalf("unsupported wrapper: %d, %v", v, err)
	}
}

// TestExecAuxProtocol probes the running container, not the image tag:
// a stale container keeps its old wrapper after an image retag.
func TestExecAuxProtocol(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
if [ "$1" = "inspect" ] && [ "$2" = "c1" ]; then
  echo '[{"Id":"c1","Config":{"Labels":{"io.agentbox.helper-protocol":"7"}}}]'
  exit 0
fi
exit 1
`)
	v, err := ExecAuxProtocol("c1")
	if err != nil || v != 7 {
		t.Fatalf("ExecAuxProtocol = %d, %v", v, err)
	}
}

// TestExecAuxProtocolDockerFailure: only the wrapper's usage exit means
// "old wrapper"; a docker failure (e.g. container not running) is an
// error, never mistaken for protocol 0.
func TestExecAuxProtocolDockerFailure(t *testing.T) {
	fakeDocker(t, `#!/bin/sh
echo "Error response from daemon: container c1 is not running" >&2
exit 1
`)
	if v, err := ExecAuxProtocol("c1"); err == nil {
		t.Fatalf("ExecAuxProtocol = %d, nil; want error", v)
	}
}

// TestEnsureConcurrentCreatesOnce is the dev-order-7 concurrency check:
// parallel first-time sessions for one workspace must produce exactly
// one docker create, serialized by the provisioning flock.
func TestEnsureConcurrentCreatesOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)

	const n = 8
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			_, _, err := Ensure(root, "default", "ghcr.io/keithcoredumped/agentbox-base:dev", io.Discard)
			errs <- err
		}()
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("Ensure: %v", err)
		}
	}

	calls, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(calls), "create "); got != 1 {
		t.Fatalf("docker create ran %d times under concurrency, want 1:\n%s", got, calls)
	}
}

func TestCreateArgsLayout(t *testing.T) {
	args := mustCreateArgs(t, createOpts{
		Name: "proj-managed-abc-g1", Hostname: "managed-proj", Root: "/Users/alice/src/proj", Profile: "default",
		ID: "id123", ImageTag: "img:tag", Digest: "sha256:x", BaseImage: "img:tag", BaseDigest: "sha256:x",
		RunDir: "/host/run/proj-managed-abc-g1", User: "alice", Home: "/Users/alice",
		Generation: 1, Version: envver.Version{Epoch: 1, Revision: 2},
	})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"create --name proj-managed-abc-g1 --init --cap-drop MKNOD --hostname managed-proj",
		"--label agentbox.managed=true",
		"--label agentbox.schema=2",
		"--label agentbox.generation=1",
		"--label agentbox.compat-epoch=1",
		"--label agentbox.revision=2",
		"--label agentbox.workspace-id=id123",
		"--label agentbox.image-digest=sha256:x",
		"--label agentbox.grants-digest=" + grants.EmptyDigest(),
		"--label agentbox.home-layout=" + homes.LayoutVersion,
		"--label agentbox.home-volume=" + homes.VolumeName,
		"-e HOME=/Users/alice",
		"-e USER=alice",
		"-e AGENTBOX_MANAGED=1",
		"-e AGENTBOX_WORKSPACE=/Users/alice/src/proj",
		"-e AGENTBOX_GUEST_PLATFORM=linux",
		"--mount type=bind,src=/Users/alice/src/proj,dst=/Users/alice/src/proj ",
		"--mount type=bind,src=/host/run/proj-managed-abc-g1/rw,dst=" + paths.GuestRunDir + " ",
		"--mount type=bind,src=/host/run/proj-managed-abc-g1/ro,dst=" + paths.GuestRODir + ",readonly ",
		"--label agentbox.run-layout=" + RunLayoutSplit,
		"-e PATH=" + paths.GuestToolsBin + ":",
		"--mount " + homes.CreateMountSpec("/Users/alice", "id123"),
		"img:tag sleep infinity",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("createArgs missing %q:\n%s", want, joined)
		}
	}
}

// A split run directory is mounted as exactly rw/ and ro/; the root, which
// holds host-only control files, never is.
func TestCreateArgsMountsOnlySplitRunParts(t *testing.T) {
	run := "/host/run/ws/1"
	args := mustCreateArgs(t, createOpts{
		Name: "n", Root: "/ws", Profile: "default", ID: "id", ImageTag: "img", Digest: "dig",
		RunDir: run, User: "alice", Home: "/home/alice", Generation: 1,
	})
	var runSpecs []string
	for i, a := range args {
		if (a == "--mount" || a == "-v") && i+1 < len(args) && strings.Contains(args[i+1], run) {
			runSpecs = append(runSpecs, args[i+1])
		}
	}
	want := []string{
		"type=bind,src=" + run + "/rw,dst=/run/agentbox",
		"type=bind,src=" + run + "/ro,dst=/run/agentbox/ro,readonly",
	}
	if strings.Join(runSpecs, "\n") != strings.Join(want, "\n") {
		t.Fatalf("run directory mounts = %q, want %q", runSpecs, want)
	}
}

func TestCreateArgsGrantMountsAndDevices(t *testing.T) {
	g := grants.Grant{
		Mounts: []grants.Mount{
			{Path: "/opt/Xilinx", Mode: grants.MountModeRO},
			{Path: "/opt/tools", Mode: grants.MountModeRW},
		},
		Devices: []grants.Device{
			{Path: "/dev/ttyUSB0", GID: 20},
			{Path: "/dev/ttyUSB1", GID: 20},
		},
	}
	args := mustCreateArgs(t, createOpts{
		Name: "n", Root: "/ws", Profile: "default", ID: "id", ImageTag: "img", Digest: "dig",
		RunDir: "/run", User: "alice", Home: "/home/alice", Grant: g, Generation: 1,
	})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--mount type=bind,src=/opt/Xilinx,dst=/opt/Xilinx,readonly ",
		"--mount type=bind,src=/opt/tools,dst=/opt/tools ",
		"--device /dev/ttyUSB0",
		"--device /dev/ttyUSB1",
		"--label agentbox.grants-digest=" + grants.Digest(g),
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("createArgs missing %q:\n%s", want, joined)
		}
	}
	if os.Getgid() == 20 {
		if strings.Contains(joined, "--group-add 20") {
			t.Errorf("group-add must skip the primary gid:\n%s", joined)
		}
	} else if strings.Count(joined, "--group-add 20") != 1 {
		t.Errorf("group-add should be deduped:\n%s", joined)
	}
}

func TestEnsureCreateIncludesGrantMount(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	fakeReaper(t)
	root := "/home/alice/src/fpga-proj"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	mount := grantMountFixture(t)
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	doc := "workspace = \"" + root + "\"\n\n[[mount]]\npath = \"" + mount + "\"\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatal(err)
	}
	calls, err := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if err != nil {
		t.Fatal(err)
	}
	want := "--mount type=bind,src=" + mount + ",dst=" + mount + ",readonly"
	if !strings.Contains(string(calls), want) {
		t.Fatalf("create missing %q:\n%s", want, calls)
	}
	if !strings.Contains(string(calls), "--label agentbox.grants-digest=") {
		t.Fatalf("create missing grants-digest:\n%s", calls)
	}
	if !strings.Contains(string(calls), "--hostname managed-fpga-proj ") {
		t.Fatalf("create missing derived hostname:\n%s", calls)
	}
}

func TestHostnameNotes(t *testing.T) {
	root := "/Users/alice/src/demo-app"
	c := Info{Labels: map[string]string{LabelWorkspace: root, LabelProfile: "work"}}
	for _, tc := range []struct {
		hostname string
		stale    bool
	}{
		{"managed-demo-app-work", false},
		{"3f2a9c0d1e2b", true}, // docker default: pre-feature container
		{"managed-demo-app", true},
	} {
		c.Hostname = tc.hostname
		notes := HostnameNotes(c)
		if want := tc.stale; (len(notes) > 0) != want || (want && notes[0] != "stale-hostname") {
			t.Errorf("HostnameNotes(%q) = %v, want stale=%v", tc.hostname, notes, tc.stale)
		}
	}
}

func grantMountFixture(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	if dirs := platform.DockerShareableDirs(); len(dirs) > 0 {
		base = filepath.Join("/tmp", "agentbox-grant-ctr-test")
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		dir, err := os.MkdirTemp(base, "m")
		if err != nil {
			t.Fatal(err)
		}
		base = dir
	}
	canon, err := workspace.Canonicalize(base)
	if err != nil {
		t.Fatal(err)
	}
	return canon
}

func TestEnsureRejectsInvalidGrant(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	fakeReaper(t)
	root := "/home/alice/src/fpga-proj"
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("workspace = \"/other\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	startEnsureDocker(t, "y", root)
	_, _, err := Ensure(root, "default", "img:tag", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "workspace grant") {
		t.Fatalf("err = %v", err)
	}
}

func TestApplyGrantRefusesActiveExec(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	c, _, err := Ensure(root, "default", "img:tag", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(paths.RunExecDir(c.RunRW()), "sess.lock")
	unlock, err := fslock.Lock(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	_, err = ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard)
	if !errors.Is(err, ErrActiveExec) {
		t.Fatalf("err = %v", err)
	}
}

// ensureUserStub makes the stub's `docker exec` exit with code, as an
// old or broken in-container agentbox-exec would.
func ensureUserStub(code int) string {
	old := `  exec)
    echo "$@" >> "$dir/calls"
    case " $* " in
      *" test -e "*)
        if [ -f "$dir/exists-yes" ]; then exit 0; fi
        exit 1 ;;
    esac
    ;;`
	return strings.Replace(ensureStub(), old,
		fmt.Sprintf("  exec)\n    echo \"$@\" >> \"$dir/calls\"; exit %d ;;", code), 1)
}

func startEnsureUserDocker(t *testing.T, id, root string, code int) {
	t.Helper()
	fakeDocker(t, ensureUserStub(code))
	dir := filepath.Dir(dockerBin)
	if err := os.WriteFile(filepath.Join(dir, "template.json"), []byte(ensureInspectTemplate(id, root)), 0o644); err != nil {
		t.Fatal(err)
	}
	entry, _ := json.Marshal(homes.Entry{ID: id, Identity: homes.NewIdentity(root, "default", id), Home: true})
	if err := os.WriteFile(filepath.Join(dir, "entry.json"), entry, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureOldWrapperRemovesContainer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/home/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureUserDocker(t, id, root, wrapperUsageExit)

	_, _, err := Ensure(root, "default", "img:tag", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "ensure-user") {
		t.Fatalf("Ensure error = %v", err)
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if !strings.Contains(string(calls), "rm -f cid1") {
		t.Fatalf("old wrapper must remove the container:\n%s", calls)
	}
}

func TestEnsureUserFailureRemovesContainer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/home/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureUserDocker(t, id, root, 1)

	_, _, err := Ensure(root, "default", "img:tag", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "ensure-user") {
		t.Fatalf("err = %v", err)
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	if !strings.Contains(string(calls), "rm -f") {
		t.Fatalf("failed ensure-user must remove the container:\n%s", calls)
	}
}

// Sessions refuse every open journal, so a create journal names reset
// (which resumes it) and unmanage (which removes it), not a session.
func TestPendingCreateHint(t *testing.T) {
	for status, want := range map[string]string{
		envstate.StatusFailed:     "run `agentbox reset` to retry creating the container, or `agentbox unmanage` to remove the workspace instead",
		envstate.StatusInProgress: "run `agentbox reset` to finish creating the container, or `agentbox unmanage` to remove the workspace instead",
	} {
		st := &envstate.File{Operation: &envstate.Operation{Kind: envstate.OpCreate, Status: status, Phase: envstate.PhaseCreating}}
		got := pendingOperationError(st).Error()
		if !strings.HasSuffix(got, "); "+want) || strings.Contains(got, "session") {
			t.Fatalf("%s: %s", status, got)
		}
	}
}

// list names an unfinished operation by OperationCommand; it must be the
// command its recovery hint leads with. A start failure caused by the
// journal adds no doctor hint after it.
func TestOperationCommandMatchesHint(t *testing.T) {
	for _, op := range []envstate.Operation{
		{Kind: envstate.OpCreate, Status: envstate.StatusInProgress},
		{Kind: envstate.OpCreate, Status: envstate.StatusFailed},
		{Kind: envstate.OpUpgrade, Status: envstate.StatusFailed},
		{Kind: envstate.OpReplace, Command: "grant apply", Status: envstate.StatusFailed},
		{Kind: envstate.OpReset, Command: "reset", Status: envstate.StatusFailed, Phase: envstate.PhaseRestoring},
		{Kind: envstate.OpRecreate, Status: envstate.StatusInProgress},
		{Kind: envstate.OpReset, Status: envstate.StatusInProgress},
	} {
		op := op
		err := pendingOperationError(&envstate.File{Operation: &op})
		cmd := OperationCommand(&op)
		if cmd == "" || !strings.Contains(err.Error(), "); run `agentbox "+cmd+"`") && !strings.Contains(err.Error(), "; run `agentbox "+cmd+"`") {
			t.Fatalf("%+v: command %q, hint %s", op, cmd, err)
		}
		if h := StartFailureHint(fmt.Errorf("start: %w", err)); h != "" {
			t.Fatalf("%+v: hint %q after %s", op, h, err)
		}
	}
	if h := StartFailureHint(errors.New("docker create failed")); h != "hint: run `agentbox doctor`\n" {
		t.Fatalf("hint %q", h)
	}
}

// A failed create blocks sessions and points at reset, which retries it.
func TestResetRetriesFailedCreate(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/home/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureUserDocker(t, id, root, 1)
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err == nil || !strings.Contains(err.Error(), "ensure-user") {
		t.Fatalf("Ensure error = %v", err)
	}
	st, _ := envstate.Load(id)
	if st == nil || st.Operation == nil || st.Operation.Kind != envstate.OpCreate || st.Operation.Status != envstate.StatusFailed {
		t.Fatalf("state %+v", st)
	}

	startEnsureDocker(t, id, root)
	_, _, err := Ensure(root, "default", "img:tag", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "run `agentbox reset` to retry creating the container") {
		t.Fatalf("session on a failed create = %v", err)
	}
	if st, _ := envstate.Load(id); st == nil || st.Operation == nil {
		t.Fatal("session settled the journal")
	}
	a := Evaluate(root, "default", "img:tag")
	if !a.Blocked || !strings.Contains(a.Messages(), "agentbox reset") || strings.Contains(a.Messages(), "first claude/codex/grok") {
		t.Fatalf("assessment %q", a.Messages())
	}

	c, err := Reset(root, "default", "img:tag", Options{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	st, _ = envstate.Load(id)
	if st == nil || st.Operation != nil || st.ContainerID != c.ID || st.ActiveGeneration != 1 {
		t.Fatalf("state after reset %+v", st)
	}
	if _, _, err := Ensure(root, "default", "img:tag", io.Discard); err != nil {
		t.Fatalf("session after reset = %v", err)
	}
}

func TestApplyGrantInvalidGrantKeepsContainer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	c, _, err := Ensure(root, "default", "img:tag", io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	path := grants.FilePath(root, "default")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("workspace = \"/other\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = ApplyGrant(root, "default", "img:tag", Options{Yes: true}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "workspace grant") {
		t.Fatalf("err = %v", err)
	}
	calls, _ := os.ReadFile(filepath.Join(filepath.Dir(dockerBin), "calls"))
	// Match docker rm calls only; exec scripts may contain rm -f lines.
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "rm -f") {
			t.Fatalf("invalid grant must not remove the container:\n%s", calls)
		}
	}
	if _, err := os.Stat(filepath.Join(c.RunRO(), "container.json")); err != nil {
		t.Fatalf("run dir must survive: %v", err)
	}
}

func TestUpgradeMissingChain(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	setImageVersion(t, 3)
	if _, _, err := Ensure(root, "default", testPublishedImage, io.Discard); err != nil {
		t.Fatal(err)
	}
	st, err := envstate.Load(id)
	if err != nil || st == nil {
		t.Fatal(err)
	}
	st.CompatEpoch = 1
	st.Revision = 1
	if err := envstate.Save(id, st); err != nil {
		t.Fatal(err)
	}
	if err := cacheRelease(testPublishedImage, &release.Manifest{
		SchemaVersion: 1,
		CompatEpoch:   1,
		Revision:      3,
		Migrations:    []release.Migration{{From: 2, To: 3, ID: "2to3"}},
	}); err != nil {
		t.Fatal(err)
	}
	_, err = Upgrade(root, "default", testPublishedImage, Options{}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadReleaseDoesNotUseCacheForUnversionedImage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeDocker(t, ensureStub())
	if err := release.SaveCached(&release.Manifest{SchemaVersion: 1, CompatEpoch: 1, Revision: 9}); err != nil {
		t.Fatal(err)
	}
	m, err := loadRelease("local:dev")
	if err != nil || m != nil {
		t.Fatalf("loadRelease local = %+v, %v; want no manifest", m, err)
	}
}

func TestLoadReleaseRejectsCacheForDifferentImage(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeDocker(t, ensureStub())
	setImageVersion(t, 2)
	if err := cacheRelease(testPublishedImage, &release.Manifest{SchemaVersion: 1, CompatEpoch: 1, Revision: 2,
		Migrations: []release.Migration{{From: 1, To: 2, ID: "cached-hop"}}}); err != nil {
		t.Fatal(err)
	}
	m, err := loadRelease("ghcr.io/another/agentbox-base:dev")
	if err == nil || m != nil || !strings.Contains(err.Error(), "agentbox upgrade") {
		t.Fatalf("different image accepted cached manifest: %+v %v", m, err)
	}
}

func TestCandidateRetryRejectsWrongWorkspaceBeforeStart(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root := "/Users/alice/src/demo-app"
	id := workspace.ID(root, "default")
	startEnsureDocker(t, id, root)
	name := workspace.ContainerName(root, "default")
	o := createOpts{Name: name, Root: root, Profile: "default", ID: id, ImageTag: "img:tag", RunDir: paths.RunDir(name),
		Home: mustHome(), Generation: 1, Version: envver.Version{Epoch: 1}, BaseImage: "img:tag", BaseDigest: "sha256:deadbeef"}
	bad := strings.NewReplacer("__CID__", "foreign", "__NAME__", name, "__GEN__", "1", "__STATE__", "exited").Replace(ensureInspectTemplate(id, root))
	bad = strings.Replace(bad, `"agentbox.workspace-id":"`+id+`"`, `"agentbox.workspace-id":"foreign"`, 1)
	dir := filepath.Dir(dockerBin)
	for _, sub := range []string{"json", "names"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "json", "foreign"), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "names", name), []byte("foreign"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := &envstate.File{Operation: &envstate.Operation{CandidateID: "foreign", CandidateName: name}}
	_, err := ensureCandidate(st, o, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("ensureCandidate = %v", err)
	}
	if calls, _ := os.ReadFile(filepath.Join(dir, "calls")); strings.Contains(string(calls), "start foreign") {
		t.Fatalf("foreign candidate was started: %s", calls)
	}
}

func TestHostMountsIncludesDockerBinds(t *testing.T) {
	mounts := hostMounts(nil, []string{"/work:/work", "/grants:/grants:ro"})
	if len(mounts) != 2 || mounts[0].Type != "bind" || mounts[0].Source != "/work" || mounts[0].ReadOnly ||
		mounts[1].Target != "/grants" || !mounts[1].ReadOnly {
		t.Fatalf("hostMounts = %+v", mounts)
	}
}

func TestCreateArgsProxyNetwork(t *testing.T) {
	g := grants.Grant{Network: "proxy"}
	args := mustCreateArgs(t, createOpts{
		Name: "n", Hostname: "managed-proj", Root: "/ws", Profile: "default", ID: "id", ImageTag: "img", Digest: "dig",
		RunDir: "/run/n", User: "alice", Home: "/home/alice", Grant: g, Generation: 1, ProxyTopology: "topo",
	})
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--network agentbox-proxy",
		"--cap-drop MKNOD",
		"--label agentbox.network=proxy",
		"--label agentbox.proxy-topology=topo",
		"-v /run/n/resolv.conf:/etc/resolv.conf:ro",
		"--hostname managed-proj",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("createArgs missing %q:\n%s", want, joined)
		}
	}
	found := false
	for _, m := range plannedMounts(g, "/ws", "/run/n", "/home/alice") {
		found = found || m.Destination == "/etc/resolv.conf" && m.Source == "/run/n/resolv.conf" && m.Mode == "ro"
	}
	if !found {
		t.Fatal("plannedMounts lacks the managed resolv.conf")
	}
}

func mustCreateArgs(t *testing.T, o createOpts) []string {
	t.Helper()
	oldMode := dockerRootless
	dockerRootless = func() (bool, error) { return false, nil }
	defer func() { dockerRootless = oldMode }()
	old := containerUser
	containerUser = func() (string, error) { return fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), nil }
	defer func() { containerUser = old }()
	args, err := createArgs(o)
	if err != nil {
		t.Fatal(err)
	}
	return args
}

func TestStartWorkspaceTagsOtherJournals(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakeReaper(t)
	root := "/home/alice/src/demo-app"
	id := workspace.ID(root, "default")
	if err := envstate.Save(id, &envstate.File{Operation: &envstate.Operation{
		Kind: envstate.OpUpgrade, Status: envstate.StatusFailed,
	}}); err != nil {
		t.Fatal(err)
	}
	startEnsureDocker(t, id, root)
	_, _, err := StartWorkspace(root, "default", "img:tag", io.Discard)
	if !errors.Is(err, ErrPendingOperation) || !strings.Contains(err.Error(), "agentbox upgrade") {
		t.Fatalf("StartWorkspace on an upgrade journal = %v", err)
	}
}

func TestLockedPlanningToleratesSessions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stubContainerMode(t, false, nil)
	root := t.TempDir()
	id := workspace.ID(root, "default")

	_, unlock, busy, err := lockedPlanning(root, "default")
	if err != nil || busy {
		t.Fatalf("idle planning = busy %v, %v", busy, err)
	}
	unlock()

	session, err := LockSession(id)
	if err != nil {
		t.Fatal(err)
	}
	_, unlock, busy, err = lockedPlanning(root, "default")
	if err != nil || !busy {
		t.Fatalf("planning with a session = busy %v, %v", busy, err)
	}
	if _, err := LockExclusive(id); !errors.Is(err, ErrActiveExec) {
		t.Fatalf("maintenance during busy planning = %v", err)
	}
	unlock()
	session()

	maint, err := LockExclusive(id)
	if err != nil {
		t.Fatal(err)
	}
	defer maint()
	if _, _, _, err := lockedPlanning(root, "default"); !errors.Is(err, ErrMaintenance) {
		t.Fatalf("planning during maintenance = %v", err)
	}
}
