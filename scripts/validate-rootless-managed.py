#!/usr/bin/env python3
"""Explicit isolated managed validation: validate-rootless-managed.py [--rootful] CLI IMAGE.

Requires a rebuilt Linux image with helper protocol 4 and local Docker. Creates
only a temporary workspace/config/HOME and deletes only its recorded resources.
No real CLI authentication files or tokens are read. Full authenticated sessions
and CUDA computation are separate checks.
"""
import argparse
import fcntl
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("--rootful", action="store_true", help="validate the rootful host UID/GID mapping instead")
parser.add_argument("cli", help="path to the freshly built Agentbox CLI")
parser.add_argument("image", help="local validation image with the formal helper")
args = parser.parse_args()
cli, image = str(Path(args.cli).resolve()), args.image
mode = "rootful" if args.rootful else "rootless"
base = Path(tempfile.mkdtemp(prefix="agentbox-" + mode + "-validation-"))
ws, home, rw, ro = [base / name for name in ("workspace", "home", "rw", "ro")]
for path in (ws, home, rw, ro):
    path.mkdir(mode=0o700)
(ro / "readable").write_text("read-only fixture")
env = dict(os.environ, DOCKER_CONFIG=os.environ.get("DOCKER_CONFIG", str(Path.home() / ".docker")), HOME=str(home), XDG_CONFIG_HOME=str(base / "config"),
           XDG_STATE_HOME=str(base / "state"), CODEX_HOME=str(home / ".codex"),
           GROK_HOME=str(home / ".grok"))
# Preserve Docker context/socket discovery, but no user authentication is passed
# to a CLI. A private HOME also prevents default auxiliary-file snapshots.
for key in list(env):
    if key.startswith(("ANTHROPIC_", "AGENTBOX_CODEX_", "XAI_")):
        env.pop(key)
config = base / "config" / "agentbox"
config.mkdir(parents=True)
(config / "config.toml").write_text("[image]\ntag = " + json.dumps(image) + "\n")
workspace_id = hashlib.sha256(("v1\x00" + str(ws) + "\x00default").encode()).hexdigest()
# Read the actual workspace ID from the CLI's state after start, rather than
# relying on this script duplicating its identity format.
cid, home_id, volume_created = None, workspace_id, False


def run(argv, *, check=True, data=None):
    p = subprocess.run([str(x) for x in argv], env=env, cwd=ws, input=data,
                       stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if check and p.returncode:
        raise RuntimeError(f"command failed ({p.returncode}): {argv}\n" +
                           p.stderr.decode(errors="replace"))
    return p


def docker(*args, **kwargs):
    return run(["docker", *args], **kwargs)


def ab(*args, **kwargs):
    return run([cli, *args], **kwargs)


def guest(script, *args):
    return docker("exec", cid, "/usr/local/bin/agentbox-exec", "--", "sh", "-c", script, "sh", *args).stdout


def wait_for(test, message, seconds=20):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        if test():
            return
        time.sleep(.2)
    raise RuntimeError(message)


volume_existed = docker("volume", "inspect", "agentbox-homes-v1", check=False).returncode == 0
try:
    options = json.loads(docker("info", "--format", "{{json .SecurityOptions}}").stdout)
    assert ("name=rootless" in options) != args.rootful, "expected " + mode + " Docker daemon"
    ab("manage", ws)
    grants = list((config / "workspaces").glob("*.toml"))
    assert len(grants) == 1
    grants[0].write_text(f"workspace = {json.dumps(str(ws))}\n" +
                         f"[[mount]]\npath = {json.dumps(str(rw))}\nmode = \"rw\"\n" +
                         f"[[mount]]\npath = {json.dumps(str(ro))}\nmode = \"ro\"\n")
    ab("start", ws)
    volume_created = not volume_existed
    ids = docker("ps", "-aq", "--filter", "label=agentbox.workspace=" + str(ws)).stdout.decode().split()
    assert len(ids) == 1, ids
    cid = ids[0]
    info = json.loads(docker("inspect", cid).stdout)[0]
    name = info["Name"].lstrip("/")
    home_id = info["Config"]["Labels"]["agentbox.home-id"]
    expected_user = f"{os.getuid()}:{os.getgid()}" if args.rootful else "0:0"
    assert info["Config"]["User"] == expected_user, info["Config"]["User"]
    assert not any(x.startswith("IS_SANDBOX=") for x in info["Config"].get("Env", []))
    assert info["HostConfig"].get("PidMode", "") != "host"
    assert not info["HostConfig"].get("Privileged", False)
    assert not any(m["Source"] in ("/proc", "/var/run/docker.sock") for m in info["Mounts"])
    username = subprocess.check_output(["id", "-un"]).decode().strip()
    identity = guest('printf "%s\\n%s\\n%s\\n%s\\n%s\\n" "$(id -u)" "$(whoami)" "$HOME" "$IS_SANDBOX" "${IS_SANDBOX+x}"').decode().splitlines()
    expected_uid = str(os.getuid()) if args.rootful else "0"
    expected_sandbox = ["", ""] if args.rootful else ["1", "x"]
    assert identity == [expected_uid, username, str(home), *expected_sandbox], identity
    guest('printf workspace > "$1/new"; printf changed >> "$1/new"; printf rw > "$2/new"; cat "$3/readable"; '
          'if printf denied > "$3/forbidden"; then exit 1; fi; '
          'test -r /run/agentbox/container.json; printf home > "$HOME/rootless-marker"', ws, rw, ro)
    for file in (ws / "new", rw / "new"):
        st = file.stat()
        assert (st.st_uid, st.st_gid) == (os.getuid(), os.getgid()), str(file)
    print("PASS " + mode + " managed create, identity, private binds, rw/ro grants, host file ownership, sandbox exec environment")
    # A fabricated fixture, rather than a user's credential, exercises the
    # exact 0700 runtime bind used for staged configuration and credentials.
    runtime = base / "state" / "agentbox" / "run" / name
    (runtime / "credential-fixture").write_text("fixture")
    (runtime / "credential-fixture").chmod(0o600)
    assert guest('cat /run/agentbox/credential-fixture') == b"fixture"
    # Verify all installed CLIs start via the formal helper without auth.
    for tool in ("claude", "codex", "grok"):
        print(tool, guest('exec "$1" --version', tool).decode().strip())
    print("Claude allow-bypass", guest('exec claude --allow-dangerously-skip-permissions --version').decode().strip())
    # Exercise the detached host reaper with a deliberately orphaned test exec.
    # Its held lock prevents premature cleanup until the child has published
    # its PID; releasing that lock simulates a shim exiting without cleanup.
    exec_id = mode + "validation"
    lock = (runtime / "exec" / (exec_id + ".lock")).open("w")
    fcntl.flock(lock.fileno(), fcntl.LOCK_EX)
    child = subprocess.Popen(["docker", "exec", "-e", "AGENTBOX_EXEC_ID=" + exec_id,
                              cid, "/usr/local/bin/agentbox-exec", "--", "sleep", "120"],
                             env=env, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
    pidfile = runtime / "exec" / (exec_id + ".pid")
    wait_for(lambda: pidfile.exists() and pidfile.stat().st_size > 0, "helper did not publish PID")
    lock.close()
    try:
        child.wait(timeout=25)
    except subprocess.TimeoutExpired:
        docker("exec", cid, "/usr/local/bin/agentbox-exec", "--kill", exec_id, check=False)
        child.wait(timeout=10)
        raise RuntimeError("host reaper did not terminate the orphaned test session")
    wait_for(lambda: not pidfile.exists(), "reaper did not clean up PID file")
    print("PASS runtime credential fixture and detached host reaper cancellation")
    ab("stop", ws)
    archive = ab("home", "export", "--id", home_id).stdout
    assert archive
    ab("home", "import", "--replace", "--id", home_id, data=archive)
    ab("start", ws)
    assert guest('cat "$HOME/rootless-marker"') == b"home"
    print("PASS HOME export, stopped replacement import and managed restart")
    print(ab("status", "--details", ws).stdout.decode())
    print("No authenticated sessions or CUDA compute are claimed by this script.")
finally:
    # Locate only this unique workspace's resources even if start partly failed.
    ids = docker("ps", "-aq", "--filter", "label=agentbox.workspace=" + str(ws), check=False).stdout.decode().split()
    for created in ids:
        if not home_id:
            p = docker("inspect", created, check=False)
            if p.returncode == 0:
                home_id = json.loads(p.stdout)[0]["Config"]["Labels"].get("agentbox.home-id")
        docker("rm", "-f", created, check=False)
    # Containers were removed directly, so the isolated state still points at
    # the deleted active container and `home rm` would refuse; drop it first.
    shutil.rmtree(base / "state", ignore_errors=True)
    home_removed = not (home_id and (cid or ids)) or ab("home", "rm", "--id", home_id, "--yes", check=False).returncode == 0
    if volume_created:
        # Docker refuses removal if another concurrent workspace references it.
        docker("volume", "rm", "agentbox-homes-v1", check=False)
    shutil.rmtree(base)
    if not home_removed:
        raise SystemExit("cleanup failed: isolated HOME " + home_id + " remains in agentbox-homes-v1")
