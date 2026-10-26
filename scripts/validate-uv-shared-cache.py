#!/usr/bin/env python3
"""Offline FUSE/rootless propagation gate. Run on the Linux Docker host.

By default it uses only temporary fixture lowers. With --lower it also mounts
that real host uv cache as a read-only overlay lower (copy-up goes to a
temporary upper; the lower itself is never written) and runs an offline uv
install against it. Does not pull images or install programs. The current host
requires timeout=0 to observe live lower changes. This script validates
the shared-cache candidate; passing it does not enable production mounts.
"""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import time
import tomllib
from urllib.parse import urlsplit


def run(*args, check=True):
    p = subprocess.run(args, capture_output=True, text=True, timeout=30)
    if check and p.returncode:
        raise RuntimeError(f'{args[0]} failed: {p.stderr.strip()}')
    return p


def require(condition, message):
    # Explicit checks keep working under python -O, which strips assert.
    if not condition:
        raise RuntimeError('check failed: ' + message)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--lower', help='optional real host cache, used only as read-only lower')
    parser.add_argument('--image', default='ghcr.io/keithcoredumped/agentbox-base:dev', help='existing local image with sh and sleep')
    args = parser.parse_args()
    result = {'gate': 'pending', 'checks': {}}
    base = None
    cid = None
    merged = None
    mounted = False
    try:
        for program in ('fuse-overlayfs', 'fusermount3', 'docker'):
            if not shutil.which(program):
                raise RuntimeError(f'missing {program}')
        if not Path('/dev/fuse').exists():
            raise RuntimeError('missing /dev/fuse')
        security = json.loads(run('docker', 'info', '--format', '{{json .SecurityOptions}}').stdout)
        if 'name=rootless' not in security:
            raise RuntimeError('rootful Docker: shared-cache candidate not supported by this gate')
        run('docker', 'image', 'inspect', args.image)
        result['fuse_overlayfs_version'] = run('fuse-overlayfs', '--version').stdout.strip()
        base = Path(tempfile.mkdtemp(prefix='agentbox-uv-gate-', dir=Path.home()))
        merged = base / 'mnt' / 'merged'
        for name in ('lower-a', 'lower-b', 'upper-a', 'upper-b', 'work-a', 'work-b', 'mnt/merged'):
            (base / name).mkdir(parents=True)
        for suffix in ('a', 'b'):
            (base / ('lower-' + suffix) / 'marker').write_text(suffix)
            (base / ('lower-' + suffix) / 'obsolete').write_text('delete-me')
            (base / ('lower-' + suffix) / 'nested').mkdir()
        def mount(suffix):
            nonlocal mounted
            opts = ','.join([f'lowerdir={base / ("lower-" + suffix)}', f'upperdir={base / ("upper-" + suffix)}', f'workdir={base / ("work-" + suffix)}', f'squash_to_uid={os.getuid()}', f'squash_to_gid={os.getgid()}', 'timeout=0'])
            run('fuse-overlayfs', '-o', opts, str(merged))
            mounted = True
        mount('a')
        require((merged / 'marker').read_text() == 'a', 'fixture lower visible')
        (base / 'lower-a' / 'late-entry').write_text('late')
        visible = False
        for _ in range(20):
            try:
                visible = (merged / 'late-entry').read_text() == 'late'
            except FileNotFoundError:
                # Directory refresh behavior is part of Q2, not an assumption.
                list(merged.iterdir())
            if visible:
                break
            time.sleep(.1)
        result['checks']['live_lower_addition'] = visible
        # Warm both positive and negative lookups before external lower changes.
        require((merged / 'obsolete').read_text() == 'delete-me', 'existing lower file visible')
        require(not (merged / 'nested' / 'late').exists(), 'negative nested lookup primed')
        (base / 'lower-a' / 'nested' / 'late').write_text('new-nested')
        result['checks']['live_nested_lower_addition'] = (merged / 'nested' / 'late').read_text() == 'new-nested'
        (base / 'lower-a' / 'obsolete').unlink()
        result['checks']['live_lower_deletion'] = not (merged / 'obsolete').exists()

        (merged / 'marker').write_text('copy-up')
        require((base / 'lower-a' / 'marker').read_text() == 'a', 'copy-up preserves fixture lower')
        require((base / 'upper-a' / 'marker').read_text() == 'copy-up', 'copy-up written to upper')
        result['checks']['fixture_copy_up_preserves_lower'] = True
        # The daemon was already running when mount() happened.
        p = run('docker', 'run', '-d', '--pull=never', '--label=agentbox.validation=uv-shared-cache', '--network=none', '--user=0:0', '--memory=128m', '--pids-limit=32', '--mount', f'type=bind,src={base / "mnt"},dst=/cache,readonly,bind-recursive=writable,bind-propagation=rslave', '--entrypoint=sh', args.image, '-c', 'sleep 180', check=False)
        if p.returncode:
            result['checks']['parent_rslave_bind'] = False
            result['detail'] = p.stderr.strip()
            result['gate'] = 'rejected-Q4'
            return result
        cid = p.stdout.strip()
        require(run('docker', 'exec', cid, 'cat', '/cache/merged/marker').stdout == 'copy-up', 'container sees merged view')
        result['checks']['parent_rslave_bind'] = True
        denied = run('docker', 'exec', cid, 'sh', '-c', 'mkdir /cache/evil', check=False)
        result['checks']['parent_readonly'] = denied.returncode != 0
        run('docker', 'exec', cid, 'sh', '-c', 'echo guest-write > /cache/merged/guest-write')
        result['checks']['fuse_child_writable'] = (base / 'upper-a' / 'guest-write').read_text().strip() == 'guest-write'
        run('fusermount3', '-u', str(merged))
        mounted = False
        mount('b')
        seen = ''
        for _ in range(20):
            seen = run('docker', 'exec', cid, 'cat', '/cache/merged/marker', check=False).stdout
            if seen == 'b':
                break
            time.sleep(.1)
        result['checks']['live_lower_switch'] = seen == 'b'
        if seen == 'b':
            run('fusermount3', '-u', str(merged))
            mounted = False
            opts = ','.join([f'lowerdir={base / "lower-b"}', f'upperdir={base / "upper-b"}', f'workdir={base / "work-b"}', f'squash_to_uid={os.getuid()}', f'squash_to_gid={os.getgid()}', 'timeout=0'])
            foreground = subprocess.Popen(['fuse-overlayfs', '-f', '-o', opts, str(merged)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            try:
                for _ in range(50):
                    if (merged / 'marker').exists():
                        break
                    time.sleep(.05)
                else:
                    raise RuntimeError('foreground FUSE mount did not become ready')
                mounted = True
                foreground.kill()
                foreground.wait(timeout=5)
                stale = run('docker', 'exec', cid, 'cat', '/cache/merged/marker', check=False)
                result['checks']['fuse_crash_detected'] = stale.returncode != 0
                run('fusermount3', '-u', '-z', str(merged))
                mounted = False
                mount('b')
                result['checks']['live_crash_recovery'] = run('docker', 'exec', cid, 'cat', '/cache/merged/marker').stdout == 'b'
            finally:
                if foreground.poll() is None:
                    foreground.kill()
                    foreground.wait(timeout=5)
        result['gate'] = ('fixture-passed-real-cache-pending' if all(result['checks'].values()) else 'rejected-fixture') if seen == 'b' else 'rejected-Q4'
        if seen != 'b' or not args.lower:
            return result
        run('fusermount3', '-u', str(merged))
        mounted = False
        lower = Path(args.lower).resolve(strict=True)
        # Snapshot root/bucket names and mtimes, and a foreign-owned lock. No
        # writes are issued to lower: copy-up goes through merged exclusively.
        snapshot = {str(p.relative_to(lower)): (p.stat().st_mtime_ns, p.stat().st_ino) for p in [lower, *lower.iterdir()]}
        result['lower_root_bucket_entry_count'] = len(snapshot) - 1
        lock = next((p for p in lower.rglob('.lock') if p.stat().st_uid != os.getuid()), None)
        if lock is None:
            raise RuntimeError('no foreign-owned .lock fixture found in real lower')
        lock_stat = lock.stat()
        original = lock.read_bytes()
        opts = ','.join([f'lowerdir={lower}', f'upperdir={base / "upper-real"}', f'workdir={base / "work-real"}', f'squash_to_uid={os.getuid()}', f'squash_to_gid={os.getgid()}', 'timeout=0'])
        for name in ('upper-real', 'work-real'):
            (base / name).mkdir()
        run('fuse-overlayfs', '-o', opts, str(merged))
        mounted = True
        (merged / lock.relative_to(lower)).write_bytes(original)
        require(lock.read_bytes() == original and lock.stat().st_mtime_ns == lock_stat.st_mtime_ns, 'foreign-owned lock unchanged in lower')
        result['checks']['foreign_owner_copy_up_preserves_lower'] = True
        # Inject host uv so bucket format/version matches exactly; no downloads.
        uv = Path(shutil.which('uv') or str(Path.home() / '.local/bin/uv')).resolve(strict=True)
        uv_cid = run('docker', 'run', '-d', '--pull=never', '--label=agentbox.validation=uv-shared-cache', '--network=none', '--user=0:0', '--memory=512m', '--pids-limit=128', '--mount', f'type=bind,src={base / "mnt"},dst=/opt/agentbox/cache/uv,readonly,bind-recursive=writable,bind-propagation=rslave', '--mount', f'type=bind,src={uv},dst=/tmp/host-uv,readonly', '--entrypoint=sh', args.image, '-c', 'sleep 180').stdout.strip()
        try:
            lockcode = 'import fcntl,sys,time; f=open(sys.argv[1],"a"); fcntl.flock(f,fcntl.LOCK_EX); print("locked",flush=True); time.sleep(5)'
            holder = subprocess.Popen(['docker', 'exec', cid, 'python3', '-c', lockcode, '/cache/merged/agentbox-gate-lock'], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            try:
                require(holder.stdout.readline().strip() == 'locked', 'lock holder acquired flock')
                contender = 'import fcntl,sys; f=open(sys.argv[1],"a"); fcntl.flock(f,fcntl.LOCK_EX|fcntl.LOCK_NB)'
                contended = run('docker', 'exec', uv_cid, 'python3', '-c', contender, '/opt/agentbox/cache/uv/merged/agentbox-gate-lock', check=False)
                result['checks']['cross_container_flock'] = contended.returncode == 1 and 'BlockingIOError' in contended.stderr
            finally:
                holder.wait(timeout=15)
            # POSIX byte-range locks are a separate primitive from flock.
            lockcode = 'import fcntl,sys,time; f=open(sys.argv[1],"a+"); fcntl.lockf(f,fcntl.LOCK_EX); print("locked",flush=True); time.sleep(3)'
            holder = subprocess.Popen(['docker', 'exec', cid, 'python3', '-c', lockcode, '/cache/merged/agentbox-gate-posix-lock'], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            try:
                require(holder.stdout.readline().strip() == 'locked', 'POSIX lock holder acquired')
                contender = 'import fcntl,sys; f=open(sys.argv[1],"a+"); fcntl.lockf(f,fcntl.LOCK_EX|fcntl.LOCK_NB)'
                p = run('docker', 'exec', uv_cid, 'python3', '-c', contender, '/opt/agentbox/cache/uv/merged/agentbox-gate-posix-lock', check=False)
                result['checks']['cross_container_fcntl'] = p.returncode == 1 and 'BlockingIOError' in p.stderr
            finally:
                holder.wait(timeout=15)
            run('docker', 'exec', uv_cid, '/tmp/host-uv', 'venv', '--offline', '/tmp/env')
            index_args = []
            for cfg in (Path('/etc/uv/uv.toml'), Path.home() / '.config/uv/uv.toml'):
                if cfg.exists():
                    uv_config = tomllib.loads(cfg.read_text())
                    index = uv_config.get('index-url')
                    for item in uv_config.get('index', []):
                        if item.get('default'):
                            index = item.get('url')
                    if index:
                        parsed = urlsplit(index)
                        if parsed.username or parsed.password or parsed.query or parsed.fragment:
                            raise RuntimeError('refusing credential-bearing or parameterized index URL')
                        index_args = ['--index-url', index]
            installed = run('docker', 'exec', '-e', 'RAYON_NUM_THREADS=2', '-e', 'TOKIO_WORKER_THREADS=2', '-e', 'UV_CONCURRENT_INSTALLS=2', '-e', 'UV_CACHE_DIR=/opt/agentbox/cache/uv/merged', '-e', 'UV_LINK_MODE=copy', uv_cid, '/tmp/host-uv', 'pip', 'install', '--offline', '--python=/tmp/env/bin/python', *index_args, 'requests', check=False)
            result['checks']['real_cache_offline_requests'] = installed.returncode == 0
            if installed.returncode:
                result['uv_detail'] = installed.stderr.strip()
        finally:
            run('docker', 'rm', '-f', uv_cid, check=False)
        after = {str(p.relative_to(lower)): (p.stat().st_mtime_ns, p.stat().st_ino) for p in [lower, *lower.iterdir()]}
        result['checks']['lower_bucket_metadata_unchanged'] = snapshot == after
        result['gate'] = ('real-cache-core-passed-extended-checks-pending' if all(result['checks'].values()) else 'rejected-real-cache') if visible else 'rejected-Q2'
        return result
    except Exception as exc:
        result['gate'] = 'unavailable'
        result['detail'] = str(exc)
        return result
    finally:
        if cid:
            run('docker', 'rm', '-f', cid, check=False)
        if mounted:
            p = run('fusermount3', '-u', '-z', str(merged), check=False)
            if p.returncode:
                raise RuntimeError('cleanup unmount failed; refusing recursive deletion: ' + str(base))
        if base is not None:
            shutil.rmtree(base)
        result['cleanup'] = 'passed'


if __name__ == '__main__':
    report = main()
    print(json.dumps(report, indent=2))
    raise SystemExit(0 if report['gate'] in ('fixture-passed-real-cache-pending', 'real-cache-core-passed-extended-checks-pending') else 1)
