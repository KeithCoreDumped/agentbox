package container

import (
	"encoding/json"
	"fmt"
	"github.com/KeithCoreDumped/agentbox/internal/mountspec"
	"github.com/KeithCoreDumped/agentbox/internal/paths"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestForwardReaperProcess(t *testing.T) {
	if id := os.Getenv("AGENTBOX_TEST_REAPER_CONTAINER"); id != "" {
		reaperPollInterval = 50 * time.Millisecond
		reaperIdleTimeout = 100 * time.Millisecond
		os.Exit(RunReaper(id))
	}
}

// Explicit opt-in only: creates an isolated, network-disabled disposable container.
func TestForwardDocker(t *testing.T) {
	if os.Getenv("AGENTBOX_FORWARD_DOCKER_TEST") != "1" {
		t.Skip("isolated Docker test is opt-in")
	}
	helper := os.Getenv("AGENTBOX_FORWARD_HELPER")
	if helper == "" {
		t.Fatal("helper binary required")
	}
	docker := func(args ...string) string {
		t.Helper()
		b, e := exec.Command("docker", args...).CombinedOutput()
		if e != nil {
			t.Fatalf("docker: %v: %s", e, b)
		}
		return string(b)
	}
	name := fmt.Sprintf("agentbox-forward-test-%d", time.Now().UnixNano())
	dir := t.TempDir()
	if e := prepareRunDir(dir, true); e != nil {
		t.Fatal(e)
	}
	if e := os.MkdirAll(filepath.Join(paths.RunRODir(dir), "tools/bin"), 0755); e != nil {
		t.Fatal(e)
	}
	for p, content := range map[string]string{paths.ContainerJSONName: "{}", "config/fixture": "preserved"} {
		if e := os.WriteFile(filepath.Join(paths.RunRODir(dir), p), []byte(content), 0644); e != nil {
			t.Fatal(e)
		}
	}
	if e := os.Symlink("/bin/echo", filepath.Join(paths.RunRODir(dir), "tools/bin/fixture")); e != nil {
		t.Fatal(e)
	}
	// The unprivileged test user must enter the 0700 run directories.
	if e := filepath.WalkDir(dir, func(p string, d os.DirEntry, e error) error {
		if e != nil || !d.IsDir() {
			return e
		}
		return os.Chmod(p, 0755)
	}); e != nil {
		t.Fatal(e)
	}
	runArgs := []string{"run", "-d", "--name", name, "--network", "none", "--user", "65534:65534", "--label", "agentbox.test=loopback-forward", "--label", LabelRunLayout + "=" + RunLayoutSplit, "--entrypoint", "sleep"}
	for _, m := range runMounts(dir) {
		runArgs = append(runArgs, "--mount", mountspec.Bind(m.Source, m.Target, m.ReadOnly))
	}
	runArgs = append(runArgs, "node:22-trixie-slim", "infinity")
	docker(runArgs...)

	defer exec.Command("docker", "rm", "-f", name).Run()
	docker("cp", helper, name+":"+GuestExecBin)
	s := &forwardService{dir: dir, id: name}
	defer func() {
		if s.host != nil {
			s.host.Close()
		}
	}()
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	go func() {
		for {
			c, e := l.Accept()
			if e != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	request := func(target string) forwardReply {
		t.Helper()
		a, b := net.Pipe()
		go s.handle(b)
		defer a.Close()
		a.SetDeadline(time.Now().Add(20 * time.Second))
		json.NewEncoder(a).Encode(target)
		var r forwardReply
		if e := json.NewDecoder(a).Decode(&r); e != nil {
			t.Fatal(e)
		}
		return r
	}
	r := request(l.Addr().String())
	if r.Code != 0 {
		t.Fatalf("register %+v", r)
	}
	probe := func() {
		t.Helper()
		docker("exec", name, "node", "-e", fmt.Sprintf(`const net=require('net');let left=50;for(let i=0;i<50;i++){const s=net.connect(%d,'127.0.0.1',()=>s.end('hello'));let out='';s.on('data',b=>out+=b);s.on('end',()=>{if(out!=='hello')process.exit(2);if(--left===0)process.exit(0)});s.on('error',()=>process.exit(3));s.setTimeout(10000,()=>process.exit(4));}`, r.Port))
	}
	probe()
	docker("exec", name, "node", "-e", `const fs=require('fs');if(fs.existsSync('/run/agentbox/proxy-forward.json')||fs.existsSync('/run/agentbox/reaper.sock'))process.exit(2);for(const p of ['/run/agentbox/ro/config/fixture','/run/agentbox/config/fixture'])if(fs.readFileSync(p,'utf8')!=='preserved')process.exit(3);try{fs.writeFileSync('/run/agentbox/ro/tools/changed','x');process.exit(4)}catch(e){if(!['EROFS','EACCES'].includes(e.code))throw e}`)
	if got := docker("exec", name, "/run/agentbox/ro/tools/bin/fixture", "preserved"); got != "preserved\n" {
		t.Fatal("tool projection missing")
	}
	s.host.Close()
	<-s.host.Done()
	s.host = nil
	entries, e := ProxyForwards(dir)
	if e != nil {
		t.Fatal(e)
	}
	s.entries = entries
	if e = s.connect(); e != nil {
		t.Fatal(e)
	}
	probe()
	docker("restart", name)
	select {
	case <-s.host.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("restart did not terminate tunnel")
	}
	if e = s.connect(); e != nil {
		t.Fatal(e)
	}
	probe()

	// Exercise the real reaper process, including persistence beyond its empty
	// session-directory timeout, SIGKILL recovery and stop-time registry cleanup.
	s.host.Close()
	<-s.host.Done()
	s.host = nil
	state, e := os.MkdirTemp("/tmp", "ab-r-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(state)
	t.Setenv("XDG_STATE_HOME", state)
	info, e := inspectByNameOrID(name)
	if e != nil || info == nil {
		t.Fatal("inspect test container")
	}
	if e = os.MkdirAll(paths.RunExecDir(info.RunRW()), 0700); e != nil {
		t.Fatal(e)
	}
	if e = saveForwards(info.RunDir(), entries); e != nil {
		t.Fatal(e)
	}
	bin, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	startReaper := func() *exec.Cmd {
		t.Helper()
		cmd := exec.Command(bin, "-test.run=^TestForwardReaperProcess$")
		cmd.Env = append(os.Environ(), "AGENTBOX_TEST_REAPER_CONTAINER="+name)
		if e = cmd.Start(); e != nil {
			t.Fatal(e)
		}
		deadline := time.Now().Add(15 * time.Second)
		for {
			status, _ := ProxyTunnelStatus(info.RunDir())
			if status == "up" {
				break
			}
			if time.Now().After(deadline) {
				cmd.Process.Kill()
				cmd.Wait()
				t.Fatal("reaper tunnel startup")
			}
			time.Sleep(50 * time.Millisecond)
		}
		return cmd
	}
	reaper := startReaper()
	defer func() {
		if reaper.ProcessState == nil {
			reaper.Process.Kill()
			reaper.Wait()
		}
	}()
	time.Sleep(300 * time.Millisecond)
	if state, _ := ProxyTunnelStatus(info.RunDir()); state != "up" {
		t.Fatal("registered reaper exited on idle")
	}
	probe()
	if st, e := os.Stat(filepath.Join(info.RunDir(), "reaper.sock")); e != nil || st.Mode().Perm() != 0600 {
		t.Fatal("control socket permissions")
	}
	reaper.Process.Kill()
	reaper.Wait()
	if state, _ := ProxyTunnelStatus(info.RunDir()); state != "down" {
		t.Fatal("dead reaper not detected")
	}
	reaper = startReaper()
	probe()
	// A dead upstream must fail existing proxy clients, never connect elsewhere.
	l.Close()
	docker("exec", name, "node", "-e", fmt.Sprintf(`const s=require('net').connect(%d,'127.0.0.1',()=>s.write('x'));s.on('error',()=>process.exit(0));s.on('close',()=>process.exit(0));s.on('data',()=>process.exit(2));s.setTimeout(5000,()=>process.exit(3));`, r.Port))
	docker("stop", name)
	stopped := make(chan error, 1)
	go func() { stopped <- reaper.Wait() }()
	select {
	case e := <-stopped:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("reaper did not stop")
	}
	if _, e := os.Stat(forwardPath(info.RunDir())); !os.IsNotExist(e) {
		t.Fatal("stopped registry not cleared")
	}

	st, e := os.Stat(filepath.Join(dir, "proxy-forward.json"))
	if e != nil || st.Mode().Perm() != 0600 {
		t.Fatal("registry permissions")
	}
	t.Log("50 concurrent half-closed echo streams passed initially, after host tunnel recreation and after docker restart; dead upstream closed client; real reaper linger, SIGKILL recovery and stop cleanup passed; tools/config projections preserved and host control excluded")
}
