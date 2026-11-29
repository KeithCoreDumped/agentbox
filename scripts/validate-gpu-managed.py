#!/usr/bin/env python3
"""Explicit Linux GPU integration check using an isolated Agentbox registry.
Usage: python3 scripts/validate-gpu-managed.py /absolute/agentbox IMAGE
Uses no real CLI authentication, never prunes globally, and removes only its
workspace container, snapshot and HOME. CUDA workload acceptance remains separate.
"""
import fcntl
import json
import os
import shutil
from pathlib import Path
import subprocess
import sys
import tempfile

if len(sys.argv) != 3:
    sys.exit(__doc__)
binary, image = str(Path(sys.argv[1]).resolve()), sys.argv[2]
base = Path(tempfile.mkdtemp(prefix="agentbox-gpu-validation-"))
root = base / "workspace"
root.mkdir()
env = dict(os.environ, CLAUDE_CONFIG_DIR=str(base / "claude-config"), XDG_CONFIG_HOME=str(base / "config"),
           XDG_STATE_HOME=str(base / "state"))
config = base / "config/agentbox"
config.mkdir(parents=True)
(config / "config.toml").write_text('[image]\ntag = ' + json.dumps(image) + '\n[session.env_passthrough]\nkeys = ["CUDA_VISIBLE_DEVICES"]\n')
for key in list(env):
    if key.startswith(("ANTHROPIC_", "OPENAI_", "XAI_")):
        del env[key]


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


def containers():
    return run("docker", "ps", "-aq", "--filter",
               "label=agentbox.workspace=" + str(root), ok=False).stdout.split()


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


volume_existed = run("docker", "volume", "inspect", "agentbox-homes-v1", ok=False).returncode == 0
workspace_id = None
success = False
try:
    ab("manage", str(root))
    gpu(True)
    ab("exec", str(root), "--", "true")
    first = check_gpu(True)
    workspace_id = first["Config"]["Labels"]["agentbox.workspace-id"]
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
        env["CUDA_VISIBLE_DEVICES"] = selected_gpu
        ab("exec", str(root), "--", "timeout", "30", "python3", "-c", kernel)
        del env["CUDA_VISIBLE_DEVICES"]
    else:
        print("CUDA compute skipped: set AGENTBOX_TEST_GPU_UUID to an idle GPU UUID")
    ab("status", "--details", str(root))
    gpu(False)
    ab("grant", "apply", str(root))
    second = check_gpu(False)
    assert first["Id"] != second["Id"]
    assert containers() == [second["Id"][:12]], "old container was not removed"
    disabled_probe = run("docker", "exec", second["Id"], "nvidia-smi", "-L", ok=False)
    default_runtime = run("docker", "info", "--format", "{{.DefaultRuntime}}").stdout.strip()
    alternate_exposure = default_runtime == "nvidia" or any(
        item.startswith("NVIDIA_VISIBLE_DEVICES=") for item in second["Config"].get("Env", []))
    if alternate_exposure:
        print("WARNING: default NVIDIA runtime or image NVIDIA_VISIBLE_DEVICES can expose GPUs "
              "even with gpu=false. DeviceRequests are off; access revocation requires separate "
              "verification. nvidia-smi exit:", disabled_probe.returncode, flush=True)
    else:
        assert disabled_probe.returncode != 0, "GPU access remains after disabling the GPU grant"
        print("PASS container without GPU grant cannot enumerate GPUs with nvidia-smi", flush=True)
    run("docker", "exec", second["Id"], "sh", "-c", "test $(cat /gpu-validation-layer) = kept")
    # Isolated HOME mount must be shared by the old and new containers.
    home_mount = lambda c: [m for m in c["HostConfig"]["Mounts"]
                            if m["Type"] == "volume"]
    assert home_mount(first) == home_mount(second)
    gpu(True)
    ab("grant", "apply", str(root))
    c = check_gpu(True)
    assert len(containers()) == 1, "old container was not removed"
    run("docker", "exec", c["Id"], "sh", "-c", "test $(cat /gpu-validation-layer) = kept")
    name = c["Name"].lstrip("/")
    run_dir = base / "state/agentbox/run" / name
    # Discover actual run mount instead of assuming the host state layout.
    guest_rw = Path(next(m["Source"] for m in c["Mounts"]
                         if m["Destination"] == "/run/agentbox"))
    run_dir = guest_rw.parent  # rw/ is mounted; host-only files stay in the root
    marker = run_dir / "gpu-driver"
    assert marker.exists(), "host driver version was not recorded"
    started = c["State"]["StartedAt"]
    marker.write_text("synthetic-old-driver\n")
    (guest_rw / "exec").mkdir(exist_ok=True)
    with (guest_rw / "exec/validation-busy.lock").open("w") as lock:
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
    ab("exec", str(root), "--", "true")
    check_gpu(True)
    print("Managed GPU lifecycle, grant apply, layer/HOME retention, busy and driver marker checks passed.")
    success = True
finally:
    # Targeted cleanup only: unmanage removes this workspace's container,
    # snapshot, grant, state, run directories and (with --delete-home) HOME.
    unmanaged = ab("unmanage", str(root), "--yes", "--delete-home", ok=False).returncode == 0
    # A failed operation can block normal CLI cleanup. Locate remaining
    # containers by this unique temporary workspace label, including candidates.
    cleanup_ok = True
    for cid in containers():
        inspected = run("docker", "inspect", cid, ok=False)
        if inspected.returncode == 0 and workspace_id is None:
            workspace_id = json.loads(inspected.stdout)[0]["Config"]["Labels"].get("agentbox.workspace-id")
        cleanup_ok = run("docker", "rm", "-f", cid, ok=False).returncode == 0 and cleanup_ok
    if not unmanaged and workspace_id:
        cleanup_ok = ab("unmanage", "--id", workspace_id, "--yes", "--delete-home",
                        ok=False).returncode == 0 and cleanup_ok
    if not volume_existed:
        # Remove only the volume created during this isolated run. Docker
        # refuses removal if another workspace has since attached a container.
        volume_cleanup = run("docker", "volume", "rm", "agentbox-homes-v1", ok=False)
        cleanup_ok = volume_cleanup.returncode == 0 and cleanup_ok
    if success and cleanup_ok:
        shutil.rmtree(base)
        print("Removed this run's temporary workspace, HOME and metadata.", flush=True)
    else:
        print("Validation metadata retained for diagnosis:", base, flush=True)
