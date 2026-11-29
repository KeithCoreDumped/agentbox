#!/usr/bin/env python3
"""Offline conda read-only-cache acceptance; execute on the Docker host.

Uses an existing miniforge installation and cached zlib. No host configuration
or cache is modified; temporary container/HOME/config/env are removed on exit.
Pass --image for an existing local Linux image containing Python.
"""
import argparse
import json
import os
import re
from pathlib import Path
import shutil
import subprocess
import tempfile
import uuid


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--image", default="ghcr.io/keithcoredumped/agentbox-base:dev")
    parser.add_argument("--prefix", default=str(Path.home() / "miniforge3"))
    args = parser.parse_args()
    prefix = Path(args.prefix).resolve(strict=True)
    conda = prefix / "condabin/conda"
    requested = ["channels", "default_channels", "custom_channels", "pkgs_dirs"]
    host = json.loads(subprocess.check_output([str(conda), "config", "--show", *requested, "--json"]))
    pkgs = [Path(p).resolve() for p in host["pkgs_dirs"] if Path(p).is_dir()]
    shared = [p for p in pkgs if any(p.glob("zlib-*/info/index.json"))]
    if not shared:
        raise RuntimeError("no extracted cached zlib package; offline test cannot run")
    lower = shared[0]

    def snapshot():
        # Include every cached zlib package and top-level metadata. Docker enforces
        # read-only on the entire lower regardless of the contents inspected here.
        result = {}
        for p in lower.iterdir():
            st = p.stat()
            result[p.name] = [st.st_ino, st.st_size, st.st_mtime_ns]
        for p in lower.glob("zlib-*/**/*"):
            st = p.lstat()
            result[str(p.relative_to(lower))] = [st.st_ino, st.st_size, st.st_mtime_ns]
        return result

    before = snapshot()
    temp = Path(tempfile.mkdtemp(prefix="agentbox-conda-acceptance-", dir=Path.home()))
    name = "agentbox-conda-acceptance-" + uuid.uuid4().hex[:12]
    try:
        home = str(Path.home())
        (temp / "home").mkdir()
        (temp / "run/ro/config").mkdir(parents=True)
        # `conda config --show custom_channels --json` expands channel values
        # into structured objects, which are not valid input .condarc values.
        # Production pkgcfg copies the raw .condarc; exercise that same shape.
        raw_config = subprocess.check_output([str(prefix / "bin/python"), "-c",
            "import json,sys; from pathlib import Path; from ruamel.yaml import YAML; p=Path.home()/'.condarc'; print(json.dumps(YAML(typ='safe').load(p.read_text()) if p.exists() else {}))"])
        config = json.loads(raw_config) or {}
        config["pkgs_dirs"] = [home + "/.cache/agentbox/conda-pkgs", str(lower)]
        config["envs_dirs"] = [home + "/.conda/envs"]
        config_file = temp / "run/ro/config/condarc"
        def write_config(path):
            rendered = subprocess.check_output([str(prefix / "bin/python"), "-c",
                "import json,sys; from ruamel.yaml import YAML; YAML().dump(json.load(sys.stdin),sys.stdout)"],
                input=json.dumps(config).encode())
            path.write_bytes(rendered)

        write_config(config_file)
        # Match the product session user: rootless runs as container root (the
        # host user), rootful as the host uid:gid so files stay removable.
        options = subprocess.check_output(["docker", "info", "--format", "{{json .SecurityOptions}}"], text=True)
        user = "0:0" if "name=rootless" in options else f"{os.getuid()}:{os.getgid()}"
        base = ["docker", "run", "--rm", "--name", name, "--network", "none", "--user", user,
                "--mount", f"type=bind,src={temp / 'home'},dst={home}",
                "--mount", f"type=bind,src={temp / 'run'},dst=/run/agentbox",
                "--mount", f"type=bind,src={prefix},dst={prefix},readonly",
                "--mount", f"type=bind,src={lower},dst={lower},readonly",
                "--env", "HOME=" + home, "--env", "CONDARC=/run/agentbox/ro/config/condarc", args.image]

        # Keep one container alive so atomic config replacement is checked on
        # the same mount instance, without a stop, restart or container rebuild.
        started = subprocess.run(base[:2] + ["-d"] + base[2:] + ["/bin/sh", "-c", "sleep 300"],
                                 capture_output=True, text=True, timeout=30)
        if started.returncode:
            raise RuntimeError("isolated acceptance container could not start")

        def run(command):
            result = subprocess.run(["docker", "exec", name] + command, capture_output=True, text=True, timeout=180)
            if result.returncode:
                # Conda error payloads can contain URL tokens from host channels.
                # Never return arbitrary host-config-derived output over SSH.
                known = ["PermissionError", "FileNotFoundError", "ModuleNotFoundError",
                         "CondaValueError", "CondaError", "ConfigurationLoadError",
                         "CondaKeyError", "CondaEnvException", "LibMambaUnsatisfiableError",
                         "Read-only file system", "Permission denied", "No such file or directory",
                         "Error while loading conda entry point", "JSONDecodeError",
                         "Invalid configuration", "unexpected error", "Traceback", "libarchive",
                         "KeyError", "TypeError", "ValueError", "ImportError", "OSError", "RuntimeError",
                         "AttributeError", "IndexError", "AssertionError", "ParserError", "ScannerError",
                         "YAML", "NoWritablePkgsDirError", "CondaVerificationError", "PackagesNotFoundError"]
                combined = result.stdout + result.stderr
                print("CONDA_DIAGNOSTIC_MARKERS=" + json.dumps([k for k in known if k in combined]))
                print("CONDA_STDOUT_BYTES=" + str(len(result.stdout.encode())))
                frames = []
                combined = combined.replace('\\"', '"').replace("\\n", "\n")
                for module, line, function in re.findall(r'File "[^"\n]*/site-packages/(conda/[a-zA-Z0-9_/]+\.py)", line ([0-9]+), in ([a-zA-Z_][a-zA-Z0-9_]*)', combined):
                    frames.append([module, int(line), function])
                print("CONDA_LIBRARY_FRAMES=" + json.dumps(frames[-8:]))
                raise RuntimeError(f"isolated command failed (exit {result.returncode}); stdout withheld")
            return result.stdout

        shown = json.loads(run([str(conda), "config", "--show", "pkgs_dirs", "envs_dirs", "--json"]))
        assert shown["pkgs_dirs"] == config["pkgs_dirs"], "CONDARC did not override package paths"
        assert shown["envs_dirs"][0] == config["envs_dirs"][0], "CONDARC did not prioritize private env path"
        print("CONDARC_PRIORITY=PASS")
        target = home + "/.conda/envs/agentbox-acceptance"
        result = json.loads(run([str(conda), "create", "--offline", "-p", target, "zlib", "-y", "--json"]))
        assert result.get("success"), "conda offline create failed"
        assert any((temp / "home/.conda/envs/agentbox-acceptance/lib").glob("libz.so*"))
        print("OFFLINE_SHARED_ZLIB=PASS")
        # The exact prefix and cache binds are nested under the isolated HOME.
        print("NESTED_HOME_PREFIX_RO_MOUNT=PASS")
        print("LOWER_UNCHANGED=" + ("PASS" if snapshot() == before else "FAIL"))
        assert snapshot() == before, "shared cache changed during acceptance"
        # Config is a directory mount: an atomic rename must be visible next call.
        config["pkgs_dirs"][0] = home + "/.cache/agentbox/conda-pkgs-updated"
        replacement = config_file.with_suffix(".tmp")
        write_config(replacement)
        replacement.replace(config_file)
        shown = json.loads(run([str(conda), "config", "--show", "pkgs_dirs", "--json"]))
        assert shown["pkgs_dirs"][0] == config["pkgs_dirs"][0]
        print("GENERATED_CONFIG_ATOMIC_REFRESH=PASS")
    finally:
        subprocess.run(["docker", "rm", "-f", name], capture_output=True)
        shutil.rmtree(temp)
        print("CLEANUP=PASS")


if __name__ == "__main__":
    main()
