#!/usr/bin/env python3
"""Explicit Linux GPU integration check using an isolated Agentbox registry.
Usage: python3 scripts/validate-gpu-managed.py /absolute/agentbox IMAGE
Uses no real CLI authentication, never prunes globally, and removes only its
workspace generations and snapshots. CUDA workload acceptance remains separate.
"""
import fcntl
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

binary, image = str(Path(sys.argv[1]).resolve()), sys.argv[2]
base = Path(tempfile.mkdtemp(prefix="agentbox-gpu-validation-"))
root = base / "workspace"
root.mkdir()
env = dict(os.environ, CLAUDE_CONFIG_DIR=str(base / "claude-config"), XDG_CONFIG_HOME=str(base / "config"),
           XDG_STATE_HOME=str(base / "state"))
config = base / "config/agentbox"
config.mkdir(parents=True)
(config / "config.toml").write_text('[image]\ntag = ' + json.dumps(image) + '\n')
for key in list(env):
    if key.startswith(("ANTHROPIC_", "OPENAI_", "XAI_")):
        del env[key]
shim = base / "claude"
shim.symlink_to(binary)


def run(*args, ok=True):
    p = subprocess.run(args, cwd=root, env=env, text=True,
                       stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    print("$", " ".join(args), "\n", p.stdout, sep="", flush=True)
    if ok and p.returncode:
        raise RuntimeError("command failed")
    return p


def ab(*args, **kwargs):
    return run(binary, *args, **kwargs)


def state():
    files = list((base / "state/agentbox/environments").glob("*.json"))
    assert len(files) == 1
    return json.loads(files[0].read_text())


def active():
    s = state()
    return json.loads(run("docker", "inspect", s["containerId"]).stdout)[0]


def gpu(enabled):
    files = list((config / "workspaces").glob("*.toml"))
    assert len(files) == 1
    files[0].write_text('workspace = ' + json.dumps(str(root)) +
                        '\ngpu = ' + str(enabled).lower() + '\n')


def check_gpu(wanted):
    c = active()
    requests = c["HostConfig"].get("DeviceRequests") or []
    assert bool(requests) == wanted, requests
    if wanted:
        assert len(requests) == 1 and requests[0]["Count"] == -1
        assert not requests[0].get("DeviceIDs")
    assert c["HostConfig"].get("PidMode", "") != "host"
    assert not c["HostConfig"].get("Privileged")
    assert all(m["Destination"] not in ("/proc", "/var/run/docker.sock")
               for m in c["Mounts"])
    return c


try:
    ab("manage", str(root))
    gpu(True)
    ab("start", str(root))
    first = check_gpu(True)
    run("docker", "exec", first["Id"], "nvidia-smi", "-L")
    run("docker", "exec", first["Id"], "sh", "-c", "echo kept >/gpu-validation-layer")
    selected_gpu = os.environ.get("AGENTBOX_TEST_GPU_UUID")
    if selected_gpu:
        metrics = run("nvidia-smi", "-i", selected_gpu,
                      "--query-gpu=memory.used,utilization.gpu",
                      "--format=csv,noheader,nounits").stdout.strip()
        memory, utilization = [int(x.strip()) for x in metrics.split(",")]
        assert memory < 64 and utilization == 0, "selected GPU is busy"
        kernel = Path(__file__).with_name("gpu-smoke.py").read_text()
        run("docker", "exec", "-e", "CUDA_VISIBLE_DEVICES=" + selected_gpu,
            first["Id"], "timeout", "30", "/usr/local/bin/agentbox-exec", "--",
            "python3", "-c", kernel)
    else:
        print("CUDA compute skipped: set AGENTBOX_TEST_GPU_UUID to an idle GPU UUID")
    ab("status", "--details", str(root))
    gpu(False)
    ab("upgrade", str(root))
    second = check_gpu(False)
    assert first["Id"] != second["Id"]
    run("docker", "exec", second["Id"], "sh", "-c", "test $(cat /gpu-validation-layer) = kept")
    # Isolated HOME mount must be shared by both generations.
    home_mount = lambda c: [m for m in c["HostConfig"]["Mounts"]
                            if m["Type"] == "volume"]
    assert home_mount(first) == home_mount(second)
    ab("rollback", "--generation", "1", str(root))
    check_gpu(True)
    gpu(True)
    c = active()
    name = c["Name"].lstrip("/")
    run_dir = base / "state/agentbox/run" / name
    # Discover actual run mount instead of assuming the host state layout.
    run_dir = Path(next(m["Source"] for m in c["Mounts"]
                        if m["Destination"] == "/run/agentbox"))
    marker = run_dir / "gpu-driver"
    assert marker.exists(), "host driver version was not recorded"
    started = c["State"]["StartedAt"]
    marker.write_text("synthetic-old-driver\n")
    (run_dir / "exec").mkdir(exist_ok=True)
    with (run_dir / "exec/validation-busy.lock").open("w") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        busy = ab("exec", str(root), "--", "true", ok=False)
        assert busy.returncode and "active sessions" in busy.stdout
        assert active()["State"]["StartedAt"] == started
        assert ab("upgrade", str(root), ok=False).returncode
    ab("exec", str(root), "--", "true")
    c = check_gpu(True)
    assert c["State"]["StartedAt"] != started
    assert marker.read_text().strip() != "synthetic-old-driver"
    ab("stop", str(root))
    ab("start", str(root))
    check_gpu(True)
    print("Managed GPU lifecycle, layer/HOME retention, rollback, busy and driver marker checks passed.")
finally:
    # Targeted cleanup only; image snapshots and run dirs belong to this registry.
    ab("prune", "--keep", "0", str(root), ok=False)
    ab("rm", str(root), ok=False)
    ab("home", "rm", str(root), "--yes", ok=False)
    # If a failed operation blocks CLI cleanup, remove only IDs recorded by
    # this isolated registry. Leave its metadata for manual diagnosis on failure.
    try:
        s = state()
        for g in s.get("generations", {}).values():
            cid = g.get("containerId")
            if cid:
                run("docker", "rm", "-f", cid, ok=False)
    except (AssertionError, FileNotFoundError):
        pass
    print("Validation metadata:", base)
