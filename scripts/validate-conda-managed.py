#!/usr/bin/env python3
"""Offline real conda-grant lifecycle: CLI IMAGE FIXTURE [--prefix PREFIX].

Requires host uv/uvx, an existing conda installation/cache, and an epoch-2 image.
Uses an isolated HOME/XDG/workspace and native CLI fixtures, without agent keys.
Only recorded temporary containers, HOME entry and local files are removed.
"""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("cli")
    p.add_argument("image")
    p.add_argument("fixture")
    p.add_argument("--prefix", default=str(Path.home() / "miniforge3"))
    a = p.parse_args()
    cli = str(Path(a.cli).resolve())
    prefix = Path(a.prefix).resolve(strict=True)
    real_home = Path.home()
    host_tools = {}
    for tool in ("uv", "uvx", "docker"):
        entry = shutil.which(tool)
        if not entry and (real_home / ".local/bin" / tool).is_file():
            entry = str(real_home / ".local/bin" / tool)
        assert entry, "required host binary absent: " + tool
        host_tools[tool] = entry
    base = Path(tempfile.mkdtemp(prefix="agentbox-conda-managed-"))
    ws, home, bindir = [base / n for n in ("workspace", "home", "bin")]
    for d in (ws, home, bindir):
        d.mkdir()
    for tool in ("claude", "codex", "grok", "gh"):
        shutil.copyfile(a.fixture, bindir / tool)
        (bindir / tool).chmod(0o755)
    for tool in ("uv", "uvx", "docker"):
        (bindir / tool).symlink_to(host_tools[tool])
    # Preserve the exact host mirror/channel values for cache identity, without
    # sending credentials to any agent CLI or writing outside the isolated HOME.
    if (real_home / ".condarc").exists():
        shutil.copyfile(real_home / ".condarc", home / ".condarc")
    config = base / "config/agentbox"
    config.mkdir(parents=True)
    (config / "config.toml").write_text("[image]\ntag = " + json.dumps(a.image) + "\n")
    env = dict(os.environ, HOME=str(home), XDG_CONFIG_HOME=str(base / "config"),
               XDG_STATE_HOME=str(base / "state"), XDG_DATA_HOME=str(base / "data"),
               XDG_CACHE_HOME=str(base / "cache"), PATH=str(bindir) + ":/usr/bin:/bin",
               CONDA_EXE=str(prefix / "bin/conda"),
               DOCKER_CONFIG=os.environ.get("DOCKER_CONFIG", str(real_home / ".docker")))
    for key in list(env):
        if key.startswith(("ANTHROPIC_", "CLAUDE_", "CODEX_", "GROK_", "XAI_", "AIONUI_", "UV_", "PIP_")):
            env.pop(key)
    shim = home / ".local/lib/agentbox/bin"
    shim.mkdir(parents=True)
    (shim / "claude").symlink_to(cli)
    env["PATH"] = str(shim) + ":" + env["PATH"]

    def run(argv, check=True, execution_env=None):
        result = subprocess.run([str(x) for x in argv], cwd=ws, env=execution_env or env,
                                capture_output=True, timeout=180)
        if check and result.returncode:
            # CLI/conda errors can contain channel credentials. Report command
            # kind and exit status; never echo arbitrary stdout/stderr.
            raise RuntimeError("isolated " + Path(str(argv[0])).name + " command failed: exit " + str(result.returncode))
        return result

    def ab(*args, **kwargs):
        return run([cli, *args], **kwargs)

    def docker(*args, **kwargs):
        return run(["docker", *args], **kwargs)

    cid = workspace_id = None
    volume_existed = docker("volume", "inspect", "agentbox-homes-v1", check=False).returncode == 0
    try:
        ab("manage", ws)
        grants = list((config / "workspaces").glob("*.toml"))
        assert len(grants) == 1
        grants[0].write_text("workspace = " + json.dumps(str(ws)) + "\nconda = true\n")
        ab("exec", ws, "--", "true")
        ids = docker("ps", "-aq", "--filter", "label=agentbox.workspace=" + str(ws)).stdout.decode().split()
        assert len(ids) == 1
        cid = ids[0]
        info = json.loads(docker("inspect", cid).stdout)[0]
        workspace_id = info["Config"]["Labels"]["agentbox.workspace-id"]
        recorded = json.loads(info["Config"]["Labels"]["agentbox.conda"])
        assert recorded["Prefix"] == str(prefix)
        assert "CONDARC=/run/agentbox/ro/config/condarc" in info["Config"]["Env"]
        for m in recorded["Mounts"]:
            mounted = [x for x in info["Mounts"] if x["Source"] == m["Path"] and x["Destination"] == m["Path"]]
            assert len(mounted) == 1 and not mounted[0]["RW"]
        print("CONDA_GRANT_LABEL_RO_MOUNTS=PASS")

        def guest(*args, check=True):
            return docker("exec", cid, "/usr/local/bin/agentbox-exec", "--", *args, check=check)

        assert guest("sh", "-c", "command -v conda").stdout.decode().strip() == "/run/agentbox/ro/tools/bin/conda"
        shown = json.loads(guest("conda", "config", "--show", "pkgs_dirs", "envs_dirs", "--json").stdout)
        assert shown["pkgs_dirs"][0] == str(home / ".cache/agentbox/conda-pkgs")
        assert shown["envs_dirs"][0] == str(home / ".conda/envs")
        result = json.loads(guest("conda", "create", "--offline", "-p", str(home / ".conda/envs/acceptance"), "zlib", "-y", "--json").stdout)
        assert result.get("success")
        guest("sh", "-c", 'test -e "$HOME/.conda/envs/acceptance/lib/libz.so"')
        print("CONDA_MANAGED_OFFLINE_SHARED_ZLIB=PASS")

        # A different launch environment must keep the recorded non-standard
        # prefix, rather than relying on CONDA_EXE or the conda PATH entry.
        minimal = dict(env)
        minimal.pop("CONDA_EXE", None)
        run([shim / "claude", "--print", "fixture"], execution_env=minimal)
        assert docker("ps", "-aq", "--filter", "label=agentbox.workspace=" + str(ws)).stdout.decode().split() == [cid]
        print("CONDA_RECORDED_PREFIX_WITHOUT_DISCOVERY_ENV=PASS")

        # Change only the isolated host condarc. Next managed call must repair
        # the generated file without changing the container identity.
        with (home / ".condarc").open("a") as f:
            f.write("\n# acceptance refresh\n")
        runtime = Path(next(m["Source"] for m in info["Mounts"] if m["Destination"] == "/run/agentbox/ro"))
        generated = runtime / "config/condarc"
        generated.write_text("invalid: fixture\n")
        run([shim / "claude", "--print", "fixture"], execution_env=minimal)
        assert "invalid: fixture" not in generated.read_text()
        assert docker("ps", "-aq", "--filter", "label=agentbox.workspace=" + str(ws)).stdout.decode().split() == [cid]
        shown = json.loads(guest("conda", "config", "--show", "pkgs_dirs", "--json").stdout)
        assert shown["pkgs_dirs"][0] == str(home / ".cache/agentbox/conda-pkgs")
        print("CONDA_MANAGED_CONFIG_REPAIR_WITHOUT_RECREATE=PASS")
        ab("stop", ws)
        ab("exec", ws, "--", "true", execution_env=minimal)
        guest("sh", "-c", 'test -e "$HOME/.conda/envs/acceptance/lib/libz.so"')
        print("CONDA_MANAGED_STOP_START_HOME_RETENTION=PASS")

        # Grant revocation is applied with grant apply: a new container keeps
        # the writable layer and the old container is removed.
        grants[0].write_text("workspace = " + json.dumps(str(ws)) + "\nconda = false\n")
        ab("grant", "apply", ws, execution_env=minimal)
        ab("exec", ws, "--", "true", execution_env=minimal)
        active = docker("ps", "-aq", "--filter", "label=agentbox.workspace=" + str(ws)).stdout.decode().split()
        assert len(active) == 1 and active[0] != cid
        cid = active[0]
        revoked = json.loads(docker("inspect", cid).stdout)[0]
        assert not revoked["Config"]["Labels"].get("agentbox.conda")
        assert not any(v.startswith("CONDARC=") for v in revoked["Config"]["Env"])
        assert not any(m["Source"] == str(prefix) for m in revoked["Mounts"])
        guest("sh", "-c", 'if command -v conda; then exit 1; fi; test -e "$HOME/.conda/envs/acceptance/lib/libz.so"')
        print("CONDA_GRANT_REVOKE_NEW_CONTAINER_HOME_RETENTION=PASS")
    finally:
        # unmanage removes this workspace's container, snapshot, grant, state,
        # run directories and (with --delete-home) HOME; the direct cleanup
        # below only handles leftovers after a failed or blocked unmanage.
        unmanaged = ab("unmanage", ws, "--yes", "--delete-home", check=False).returncode == 0
        ids = docker("ps", "-aq", "--filter", "label=agentbox.workspace=" + str(ws), check=False).stdout.decode().split()
        for item in ids:
            docker("rm", "-f", item, check=False)
        snapshots = docker("image", "ls", "-q", "--no-trunc", "--filter", "label=io.agentbox.snapshot=true",
                           "--filter", "label=agentbox.workspace=" + str(ws), check=False).stdout.decode().split()
        for image in snapshots:
            docker("image", "rm", image, check=False)
        home_removed = True
        if not unmanaged and workspace_id:
            # Containers were removed directly, so the isolated state may still
            # point at a deleted container; drop it and remove the HOME by ID.
            shutil.rmtree(base / "state", ignore_errors=True)
            home_removed = ab("unmanage", "--id", workspace_id, "--yes", "--delete-home", check=False).returncode == 0
        if not volume_existed:
            docker("volume", "rm", "agentbox-homes-v1", check=False)
        shutil.rmtree(base)
        print("CLEANUP=" + ("PASS" if home_removed else "FAIL isolated HOME " + workspace_id[:12] + " remains"))


if __name__ == "__main__":
    main()
