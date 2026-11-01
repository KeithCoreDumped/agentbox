#!/usr/bin/env python3
"""Offline managed uv acceptance on a Linux rootless Docker host.

Run only after authorization: CLI IMAGE --lower /path/to/host/uv/cache.
Uses an existing image and host uv, isolated HOME/XDG under a temporary HOME
subdirectory, and two managed workspaces. Docker create/run is forced offline;
pulls/builds are rejected. Only the isolated FUSE process is killed. Real lower
is never directly written. Deletion/clean tests use a tiny generated wheel and
an isolated lower. JSON reports measured checks; fixture timings are not a
representative shared-cache performance acceptance. Host reboot is not tested.
"""
import argparse
import errno
import fcntl
import hashlib
import json
import os
from pathlib import Path
import shlex
import shutil
import signal
import subprocess
import tempfile
import time
import zipfile

GUEST = '/opt/agentbox/cache/uv/merged'


class AcceptanceComplete(Exception):
    """Finish selected acceptance while retaining the common cleanup path."""

# Normalize duplicate safe options; reject attempts to enable networking/pulls.
DOCKER_WRAPPER = '''#!/usr/bin/python3
import os, sys
docker = DOCKER_LITERAL
args = sys.argv[1:]
if args[0] in ('pull', 'build', 'login'):
    raise SystemExit(97)
if args[0] in ('create', 'run'):
    clean = [args[0], '--network=none', '--pull=never']
    i = 1
    while i < len(args):
        arg = args[i]
        if arg in ('--network', '--net', '--pull'):
            i += 1
            value = args[i]
            expected = 'never' if arg == '--pull' else 'none'
            if value != expected:
                raise SystemExit(97)
        elif arg.startswith(('--network=', '--net=', '--pull=')):
            value = arg.split('=', 1)[1]
            expected = 'never' if arg.startswith('--pull=') else 'none'
            if value != expected:
                raise SystemExit(97)
        else:
            clean.append(arg)
        i += 1
    args = clean
os.execv(docker, [docker, *args])
'''


def require(value, message):
    if not value:
        raise RuntimeError(message)


def snapshot(root):
    # Bounded metadata sample, not a recursive immutability proof.
    return {str(p.relative_to(root)): (p.lstat().st_ino, p.lstat().st_mtime_ns)
            for p in [root, *root.iterdir()]}


def fixture_snapshot(root):
    # Complete content/metadata check only for tiny generated fixtures.
    return {str(p.relative_to(root)): {
        'inode': p.lstat().st_ino, 'mtime_ns': p.lstat().st_mtime_ns,
        'mode': p.lstat().st_mode,
        'link': os.readlink(p) if p.is_symlink() else None,
        'sha256': hashlib.sha256(p.read_bytes()).hexdigest()
        if p.is_file() and not p.is_symlink() else None}
        for p in [root, *root.rglob('*')]}


def make_wheel(wheel):
    with zipfile.ZipFile(wheel, 'w') as z:
        for path, content in {
            'abx_cache_probe.py': 'VALUE = 42\n',
            'abx_cache_probe-1.0.dist-info/METADATA': 'Metadata-Version: 2.1\nName: abx-cache-probe\nVersion: 1.0\n',
            'abx_cache_probe-1.0.dist-info/WHEEL': 'Wheel-Version: 1.0\nGenerator: agentbox-validation\nRoot-Is-Purelib: true\nTag: py3-none-any\n',
            'abx_cache_probe-1.0.dist-info/RECORD': ''}.items():
            z.writestr(path, content)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('cli')
    parser.add_argument('image')
    parser.add_argument('--lower', required=True)
    parser.add_argument('--hardlinks', action='store_true', help='run hardlink acceptance (items 11-20)')
    parser.add_argument('--hardlink-phase', choices=('all', 'fixtures', 'upgrade'), default='all',
                        help='run all checks, private-fixture checks, or only item 18 upgrade checks')
    parser.add_argument('--only-hardlinks', action='store_true', help='skip the separate I1-I4 regression suite')
    parser.add_argument('--legacy-cli', type=Path, help='previous-protocol CLI for genuine existing-container upgrade acceptance')
    parser.add_argument('--legacy-manifest', type=Path, help='cached manifest matching the previous-protocol image')
    parser.add_argument('--legacy-image', default='ghcr.io/keithcoredumped/agentbox-base:e2-r2')
    parser.add_argument('--allow-real-lower-links', action='store_true',
                        help='explicit authorization to temporarily link selected requests/torch archives')
    parser.add_argument('--index-url', default='https://pypi.org/simple',
                        help='credential-free index matching the cached requests')
    parser.add_argument('--manifest', type=Path, default=Path(os.environ.get('XDG_STATE_HOME', str(Path.home()/'.local/state')))/'agentbox/release/manifest.json',
                        help='existing local manifest; its .image binding must match IMAGE')
    args = parser.parse_args()
    require(not args.only_hardlinks or args.hardlinks, '--only-hardlinks requires --hardlinks')
    require(args.hardlink_phase != 'upgrade' or (args.hardlinks and args.only_hardlinks and args.legacy_cli),
            '--hardlink-phase upgrade requires --hardlinks --only-hardlinks --legacy-cli')
    require(not args.hardlinks or args.hardlink_phase == 'upgrade' or args.allow_real_lower_links,
            '--hardlinks requires separate authorization: --allow-real-lower-links')
    from urllib.parse import urlsplit
    url = urlsplit(args.index_url)
    require(url.scheme in ('https', 'http') and url.hostname and
            not url.username and not url.password and not url.query and not url.fragment,
            'index must be a credential-free HTTP(S) URL')
    result = {'status': 'pending', 'checks': {}, 'pending': [
        'host reboot recovery', 'representative uv lock/sync performance',
        'remote execution and review of results']}
    base = None
    env = None
    lower = Path(args.lower).resolve(strict=True)
    cli = str(Path(args.cli).resolve(strict=True))
    docker_bin = shutil.which('docker')
    fuse_bin = shutil.which('fuse-overlayfs')
    unmount_bin = shutil.which('fusermount3')
    uv_bin = shutil.which('uv')
    before = None
    homes = set()
    workspaces = []
    merged = None
    processes = []

    def run(argv, check=True, cwd=None, timeout=180):
        p = subprocess.run([str(x) for x in argv], cwd=cwd, env=env,
                           capture_output=True, text=True, timeout=timeout)
        if check and p.returncode:
            raise RuntimeError(f'{argv[0]} {argv[1:3]} exited {p.returncode}: {p.stderr[-1500:]}')
        return p

    def docker(*argv, **kw):
        return run([docker_bin, *argv], **kw)

    def ab(ws, *argv, **kw):
        return run([cli, *argv], cwd=ws, **kw)

    def ids(ws):
        return docker('ps', '-aq', '--filter', 'label=agentbox.workspace='+str(ws)).stdout.split()

    def current(ws):
        values = [json.loads(docker('inspect', cid).stdout)[0] for cid in ids(ws)]
        for info in values:
            homes.add(info['Config']['Labels']['agentbox.workspace-id'])
        # Maintenance removes the old container, so a workspace has exactly one.
        require(len(values) == 1, 'expected exactly one container for '+str(ws))
        return values[0]

    def guest(cid, *argv, check=True):
        return docker('exec', '-e', 'RAYON_NUM_THREADS=2', '-e', 'TOKIO_WORKER_THREADS=2',
                      '-e', 'UV_CONCURRENT_INSTALLS=2', cid,
                      '/usr/local/bin/agentbox-exec', '--', *argv, check=check)

    def managed(ws):
        # Native fixture only triggers the real managed lifecycle; package work
        # below runs the actual host uv in the resulting formal container.
        return run([base/'home/.local/lib/agentbox/bin/claude', '--print', 'cache-check'], cwd=ws)

    def check(name, value):
        result['checks'][name] = bool(value)
        print(json.dumps({'check': name, 'passed': bool(value)}), flush=True)
        require(value, name)

    def home_entries():
        if docker('volume', 'inspect', 'agentbox-homes-v1', check=False).returncode:
            return []
        return json.loads(docker('run', '--rm', '--pull=never', '--network=none',
                                '--mount', 'type=volume,src=agentbox-homes-v1,dst=/agentbox-homes,readonly',
                                args.image, '/usr/local/bin/agentbox-exec', '--home-list', '/agentbox-homes').stdout)

    def kill_fuse():
        matches = []
        for proc in Path('/proc').glob('[0-9]*'):
            try:
                if proc.stat().st_uid != os.getuid():
                    continue
                argv = (proc/'cmdline').read_bytes().split(b'\0')
                if str(merged).encode() in argv and b'fuse-overlayfs' in Path(os.fsdecode(argv[0])).name.encode():
                    matches.append(int(proc.name))
            except (OSError, IndexError):
                continue
        require(len(matches) == 1, 'cannot identify unique isolated FUSE process')
        os.kill(matches[0], signal.SIGKILL)
        time.sleep(0.2)

    try:
        require(all((docker_bin, fuse_bin, unmount_bin, uv_bin)), 'missing Docker/uv/FUSE dependency')
        require(Path('/dev/fuse').exists(), 'missing /dev/fuse')
        security = json.loads(docker('info', '--format', '{{json .SecurityOptions}}').stdout)
        require('name=rootless' in security, 'requires rootless Docker')
        image_info = json.loads(docker('image', 'inspect', args.image).stdout)[0]
        require(lower.is_dir(), 'lower must be a directory')
        before = snapshot(lower)
        result['real_lower_sample_before'] = before
        volume_existed = docker('volume', 'inspect', 'agentbox-homes-v1', check=False).returncode == 0
        lock = next((p for p in lower.rglob('.lock') if p.stat().st_uid != os.getuid()), None)
        require(lock is not None, 'real cache needs a foreign-owned lock for copy-up acceptance')
        lock_bytes, lock_time = lock.read_bytes(), lock.stat().st_mtime_ns
        result['real_lower_lock_before'] = [str(lock), hashlib.sha256(lock_bytes).hexdigest(), lock_time]
        base = Path(tempfile.mkdtemp(prefix='agentbox-uv-managed-', dir=Path.home()))
        result['isolated_base'] = str(base)
        for sub in ('home', 'bin', 'state', 'config', 'cache', 'data', 'workspace-a', 'workspace-b'):
            (base/sub).mkdir()
        workspaces = [base/'workspace-a', base/'workspace-b']
        env = dict(os.environ, HOME=str(base/'home'), XDG_STATE_HOME=str(base/'state'),
                   XDG_CONFIG_HOME=str(base/'config'), XDG_CONFIG_DIRS=str(base/'etc'),
                   XDG_DATA_HOME=str(base/'data'), XDG_CACHE_HOME=str(base/'cache'),
                   DOCKER_CONFIG=os.environ.get('DOCKER_CONFIG', str(Path.home()/'.docker')),
                   UV_CACHE_DIR=str(lower), RAYON_NUM_THREADS='2', TOKIO_WORKER_THREADS='2',
                   UV_CONCURRENT_INSTALLS='2', UV_PYTHON_DOWNLOADS='never')
        for key in list(env):
            if key.startswith(('ANTHROPIC_', 'CODEX_', 'GROK_', 'XAI_', 'AIONUI_', 'PIP_')):
                env.pop(key)
            if key.startswith('UV_') and key not in ('UV_CACHE_DIR', 'UV_PYTHON_DOWNLOADS', 'UV_CONCURRENT_INSTALLS'):
                env.pop(key)
        bindir = base/'bin'
        # Prevent pulls, and keep both formal and auxiliary containers offline.
        wrapper = bindir/'docker'
        wrapper.write_text(DOCKER_WRAPPER.replace('DOCKER_LITERAL', repr(docker_bin)))
        wrapper.chmod(0o700)
        for name, target in [('uv', uv_bin), ('uvx', uv_bin), ('fuse-overlayfs', fuse_bin), ('fusermount3', unmount_bin)]:
            (bindir/name).symlink_to(target)
        source = base/'native.c'
        source.write_text('#include <stdio.h>\nint main(void){puts("1.0.0 fixture");return 0;}\n')
        run(['cc', source, '-o', bindir/'claude'])
        for name in ('codex', 'grok', 'gh', 'ccstatusline'):
            shutil.copy2(bindir/'claude', bindir/name)
        shim = base/'home/.local/lib/agentbox/bin'
        shim.mkdir(parents=True)
        (shim/'claude').symlink_to(cli)
        env['PATH'] = str(shim)+':'+str(bindir)+':/usr/bin:/bin'
        cfg = base/'config/agentbox'
        cfg.mkdir()
        (cfg/'config.toml').write_text('[image]\ntag = '+json.dumps(args.image)+'\n')
        labels = image_info['Config'].get('Labels') or {}
        if labels.get('io.agentbox.revision'):
            manifest = json.loads(args.manifest.read_text())
            binding_path = Path(str(args.manifest)+'.image')
            binding = json.loads(binding_path.read_text())
            require(binding['ref'] == args.image and binding['id'] == image_info['Id'] and
                    str(manifest['revision']) == labels['io.agentbox.revision'] and
                    str(manifest['compatEpoch']) == labels['io.agentbox.compat-epoch'],
                    'cached environment manifest/binding must match the existing local image')
            release = base/'state/agentbox/release'
            release.mkdir(parents=True)
            shutil.copy2(args.manifest, release/'manifest.json')
            shutil.copy2(binding_path, release/'manifest.json.image')
        uvcfg = base/'config/uv/uv.toml'
        uvcfg.parent.mkdir()
        uvcfg.write_text('index-url = '+json.dumps(args.index_url)+'\n'+
                        ('link-mode = "copy"\n' if args.hardlinks else ''))
        cache = base/'cache/agentbox/uv'
        merged = cache/'mnt/merged'

        def grant(ws, enabled):
            files = list((cfg/'workspaces').glob('*.toml'))
            path = next(p for p in files if json.dumps(str(ws)) in p.read_text())
            path.write_text('workspace = '+json.dumps(str(ws))+'\nuv = '+str(enabled).lower()+'\n')

        wa, wb = workspaces
        ab(wa, 'manage', wa)
        ab(wa, 'exec', wa, '--', 'true')
        old = current(wa)
        check('ungranted_container_unchanged', not old['Config']['Labels'].get('agentbox.uv') and
              not any(m['Destination'] == GUEST.rsplit('/', 1)[0] for m in old['Mounts']))
        grant(wa, True)
        ab(wa, 'grant', 'apply', wa)
        ia = current(wa)
        ca = ia['Id']
        check('grant_apply_replaces_container', ca != old['Id'] and ia['Config']['Labels']['agentbox.uv'] == 'true')
        ab(wb, 'manage', wb)
        grant(wb, True)
        ab(wb, 'exec', wb, '--', 'true')
        ib = current(wb)
        cb = ib['Id']
        check('new_granted_container', ib['Config']['Labels']['agentbox.uv'] == 'true')
        for info in (ia, ib):
            m = next(m for m in info['HostConfig']['Mounts'] if m['Target'] == GUEST.rsplit('/', 1)[0])
            check('mount_'+info['Id'][:12], m['ReadOnly'] and m['BindOptions']['Propagation'] == 'rslave' and
                  m['BindOptions']['ReadOnlyNonRecursive'])
            check('configuration_'+info['Id'][:12], GUEST in guest(info['Id'], 'cat', '/etc/uv/uv.toml').stdout)
        guest(ca, 'sh', '-c', 'if touch /opt/agentbox/cache/uv/forbidden 2>/dev/null; then exit 1; fi')
        managed(wa)
        if args.hardlinks:
            from validate_uv_links import validate, validate_upgrade
            if args.legacy_cli:
                validate_upgrade(locals())
            if args.hardlink_phase == 'upgrade':
                from validate_uv_links import validate_broker_protocol
                validate_broker_protocol(locals())
                result['acceptance_scope'] = '18: existing-container upgrade and broker protocol mismatch only'
            else:
                validate(locals())
            if args.only_hardlinks:
                after = snapshot(lower)
                result['real_lower_sample_after'] = after
                result['real_lower_lock_after'] = [str(lock), hashlib.sha256(lock.read_bytes()).hexdigest(), lock.stat().st_mtime_ns]
                check('real_lower_final_sample_unchanged', after == before and
                      lock.read_bytes() == lock_bytes and lock.stat().st_mtime_ns == lock_time)
                raise AcceptanceComplete()
        (merged/lock.relative_to(lower)).write_bytes(lock_bytes)
        check('foreign_owner_copy_up_preserves_lower', lock.read_bytes() == lock_bytes and lock.stat().st_mtime_ns == lock_time)
        for cid in (ca, cb):
            guest(cid, 'uv', 'venv', '--offline', '--python', '/usr/bin/python3', '/tmp/env')
        install = ['uv', 'pip', 'install', '--offline', '--python', '/tmp/env/bin/python', 'requests']
        for cid in (ca, cb):
            p = subprocess.Popen([docker_bin, 'exec', '-e', 'RAYON_NUM_THREADS=2', '-e', 'TOKIO_WORKER_THREADS=2',
                                  '-e', 'UV_CONCURRENT_INSTALLS=2', cid, '/usr/local/bin/agentbox-exec', '--', *install],
                                 env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            processes.append(p)
        for p in processes:
            _, error = p.communicate(timeout=180)
            require(p.returncode == 0, 'concurrent real-cache install failed: '+error.decode()[-1000:])
        check('concurrent_real_uv_installs', True)
        check('real_lower_metadata_sample_unchanged', snapshot(lower) == before)

        # Invalidate an already live view, rather than testing only cold failure.
        env['UV_CACHE_DIR'] = str(base/'missing-lower')
        managed(wa)
        check('invalid_lower_unmounts_previous_live_view',
              all(guest(cid, *install, check=False).returncode != 0 for cid in (ca, cb)))
        doctor = ab(wa, 'doctor', check=False)
        output = doctor.stdout+doctor.stderr
        result['invalid_lower_doctor'] = output
        check('invalid_lower_doctor_identifies_own_container', doctor.returncode != 0 and
              any(ia['Name'].lstrip('/') in line and 'uv:' in line and 'missing-lower' in line
                  for line in output.splitlines()))
        check('invalid_lower_keeps_container', current(wa)['Id'] == ca)
        env['UV_CACHE_DIR'] = str(lower)
        managed(wa)
        check('valid_lower_restores_cache_after_invalidation', guest(ca, *install).returncode == 0)

        # An unmount helper failure must block a new invocation using a stale
        # view. Use a failing wrapper so /usr/bin cannot satisfy a missing PATH
        # entry, and force invalidation by selecting an invalid lower.
        (bindir/'fusermount3').unlink()
        (bindir/'fusermount3').write_text('#!/bin/sh\nexit 1\n')
        (bindir/'fusermount3').chmod(0o700)
        env['UV_CACHE_DIR'] = str(base/'missing-lower')
        blocked = run([base/'home/.local/lib/agentbox/bin/claude', '--print', 'cache-check'], cwd=wa, check=False)
        result['retained_mount_error'] = blocked.stdout+blocked.stderr
        check('retained_unavailable_mount_blocks_managed', blocked.returncode != 0 and
              'cannot invalidate previous cache view' in result['retained_mount_error'])
        (bindir/'fusermount3').unlink()
        (bindir/'fusermount3').symlink_to(unmount_bin)
        env['UV_CACHE_DIR'] = str(lower)
        managed(wa)
        check('restoring_helper_recovers_same_container', current(wa)['Id'] == ca and
              guest(ca, *install).returncode == 0)

        kill_fuse()
        check('dead_fuse_uv_fails', guest(ca, *install, check=False).returncode != 0)
        managed(wa)
        check('next_managed_call_recovers_same_container', current(wa)['Id'] == ca and guest(ca, *install).returncode == 0)

        # Switch only to a newly generated, tiny lower for destructive tests.
        wheel = wa/'abx_cache_probe-1.0-py3-none-any.whl'
        make_wheel(wheel)
        fixture_install = ['uv', 'pip', 'install', '--offline', '--reinstall', '--python', '/tmp/env/bin/python', str(wheel)]

        def seed_fixture_lower(name):
            # Keep lower outside all writable workspace binds. Seed through the
            # guest view: uv direct-wheel metadata can contain absolute archive
            # paths, which must name GuestMerged, not a host-only cache path.
            fixture = base/name
            fixture.mkdir()
            env['UV_CACHE_DIR'] = str(fixture)
            managed(wa)
            before = fixture_snapshot(fixture)
            guest(ca, *fixture_install)
            active = json.loads((cache/'active.json').read_text())
            lower_id = active['lower_id']
            require(len(lower_id) == 16 and all(c in '0123456789abcdef' for c in lower_id), 'invalid fixture lower ID')
            upper = cache/lower_id/'upper'
            check('new_content_only_in_upper_'+name, fixture_snapshot(fixture) == before and any(upper.iterdir()))
            # Copy the visible tree, not raw overlay storage (which contains
            # whiteout devices and inaccessible transient uv directories).
            # lower is outside merged; uv is idle and added paths duplicate
            # existing upper paths, so copying does not introduce recursion.
            shutil.copytree(merged, fixture, symlinks=True, dirs_exist_ok=True,
                            ignore=shutil.ignore_patterns('.tmp*'))
            kill_fuse()
            run([unmount_bin, '-u', '-z', merged])
            require(not os.path.ismount(merged), 'fixture view still mounted')
            # uv may leave mode-000 temporary directories in this isolated
            # upper. Make only its own directories traversable for cleanup.
            for parent, dirs, _ in os.walk(upper):
                os.chmod(parent, 0o700)
                for directory in dirs:
                    child = Path(parent)/directory
                    if not child.is_symlink():
                        child.chmod(0o700)
            shutil.rmtree(upper)
            shutil.rmtree(cache/lower_id/'work')
            managed(wa)
            # This time all cached payload is in lower, with an empty upper.
            before = fixture_snapshot(fixture)
            guest(ca, *fixture_install)
            check('seeded_lower_reusable_'+name, fixture_snapshot(fixture) == before)
            return fixture

        old_id = json.loads((cache/'active.json').read_text())['lower_id']
        fixture = seed_fixture_lower('fixture-lower')
        active = json.loads((cache/'active.json').read_text())
        check('lower_switch_and_old_upper_removed', active['lower'] == str(fixture) and
              not (cache/old_id).exists() and current(wa)['Id'] == ca)
        marker = fixture/'live-marker'
        marker.write_text('visible')
        check('managed_mount_observes_live_lower_addition',
              all(guest(cid, 'cat', GUEST+'/live-marker').stdout == 'visible' for cid in (ca, cb)))
        marker.unlink()
        check('managed_mount_observes_live_lower_deletion',
              guest(ca, 'test', '!', '-e', GUEST+'/live-marker').returncode == 0)
        # Refresh cached metadata through merged before removing archive targets.
        archives = list(fixture.glob('archive-*'))
        require(archives, 'fixture cache has no archive bucket: update acceptance for this uv version')
        for p in fixture.rglob('*'):
            if p.is_file() and not p.is_symlink() and not any(a in p.parents for a in archives):
                (merged/p.relative_to(fixture)).write_bytes(p.read_bytes())
        for archive in archives:
            require(fixture in archive.resolve().parents, 'refuse non-fixture archive removal')
            shutil.rmtree(archive)
        observed = guest(ca, *fixture_install, check=False)
        result['archive_deletion_exit'] = observed.returncode
        result['archive_deletion_output'] = observed.stdout+observed.stderr
        if observed.returncode:
            # User-approved manual recovery: remove stale package references
            # through the union, leaving the real host cache untouched.
            recovery_before = fixture_snapshot(fixture)
            cleaned = guest(ca, 'uv', 'cache', 'clean', 'abx-cache-probe', check=False)
            result['package_recovery_output'] = cleaned.stdout+cleaned.stderr
            check('manual_package_clean_succeeds', cleaned.returncode == 0)
            recovered = guest(ca, *fixture_install, check=False)
            result['package_recovery_install_output'] = recovered.stdout+recovered.stderr
            check('manual_package_clean_then_install_recovers', recovered.returncode == 0)
            check('manual_recovery_preserves_lower', fixture_snapshot(fixture) == recovery_before)
            kill_fuse()
            managed(wa)
            check('manual_recovery_survives_remount', guest(ca, *fixture_install).returncode == 0)
        else:
            check('fixture_archive_deletion_uv_recovers_automatically', True)
        # Whiteout restoration is a separate test with a complete lower.
        # Re-cleaning the repaired upper over the deliberately broken lower
        # would expose its old dangling references again after a remount.
        fixture = seed_fixture_lower('complete-clean-fixture-lower')
        result['whiteout_checks_use_separate_complete_lower'] = True
        clean_before = fixture_snapshot(fixture)
        guest(ca, 'uv', 'cache', 'clean', 'abx-cache-probe')
        result['clean_lower_before'] = clean_before
        result['clean_lower_after'] = fixture_snapshot(fixture)
        check('package_cache_clean_preserves_fixture_lower', result['clean_lower_after'] == clean_before)
        kill_fuse()
        managed(wa)
        check('package_cache_clean_then_remount_uv_recovers', guest(ca, *fixture_install).returncode == 0)
        # Explicitly scoped fixture microbenchmark, not a production threshold.
        project = wa/'benchmark'
        project.mkdir()
        (project/'pyproject.toml').write_text('[project]\nname="cache-benchmark"\nversion="1.0"\ndependencies=['+
                                           json.dumps('abx-cache-probe @ '+wheel.as_uri())+']\n')
        result['fixture_timings_seconds'] = {}
        for mode, location in [('shared', GUEST), ('private', '/tmp/uv-private-benchmark')]:
            timings = {}
            for command in ('lock', 'sync'):
                start = time.monotonic()
                guest(ca, 'uv', command, '--offline', '--cache-dir', location, '--project', str(project), '--python', '/usr/bin/python3')
                timings[command] = time.monotonic()-start
            result['fixture_timings_seconds'][mode] = timings
            guest(ca, 'sh', '-c', 'rm -rf '+shlex.quote(str(project/'.venv'))+' '+shlex.quote(str(project/'uv.lock')))
        # Isolated forced mount failure; the fixed path must remain in config.
        kill_fuse()
        fuse_wrapper = bindir/'fuse-overlayfs'
        fuse_wrapper.unlink()
        fuse_wrapper.write_text('#!/bin/sh\nexit 1\n')
        fuse_wrapper.chmod(0o700)
        managed(wa)
        check('unavailable_keeps_fixed_config', GUEST in guest(ca, 'cat', '/etc/uv/uv.toml').stdout)
        check('unavailable_uv_fails', guest(ca, *fixture_install, check=False).returncode != 0)
        doctor = ab(wa, 'doctor', check=False)
        result['forced_mount_failure_doctor'] = doctor.stdout+doctor.stderr
        check('unavailable_doctor_fails', doctor.returncode != 0 and
              any(ia['Name'].lstrip('/') in line and 'uv:' in line and 'mount inactive' in line
                  for line in result['forced_mount_failure_doctor'].splitlines()))
        logs = (base/'state/agentbox/logs/agentbox.jsonl').read_text()
        check('unavailable_notice_logged', 'uv-cache-unavailable' in logs)
        fuse_wrapper.unlink()
        fuse_wrapper.symlink_to(fuse_bin)
        managed(wa)
        grant(wa, False)
        ab(wa, 'grant', 'apply', wa)
        revoked = current(wa)
        check('revocation_clears_snapshot_label_and_mount', not revoked['Config']['Labels'].get('agentbox.uv') and
              not any(m['Destination'] == GUEST.rsplit('/', 1)[0] for m in revoked['Mounts']))
        check('revocation_removes_fixed_config', 'cache-dir' not in guest(revoked['Id'], 'cat', '/etc/uv/uv.toml').stdout)
        check('real_lower_final_sample_unchanged', snapshot(lower) == before and
              lock.read_bytes() == lock_bytes and lock.stat().st_mtime_ns == lock_time)
        result['pending'].remove('remote execution and review of results')
        result['status'] = 'managed-functional-checks-passed-extended-acceptance-pending'
    except AcceptanceComplete:
        result['pending'].remove('remote execution and review of results')
        result['status'] = ('item-18-checks-passed-remaining-acceptance-listed'
                            if args.hardlink_phase == 'upgrade' else
                            'hardlink-checks-passed-remaining-acceptance-listed')
    except Exception as exc:
        result['status'] = 'failed'
        result['error'] = str(exc)
    finally:
        for p in processes:
            if p.poll() is None:
                p.kill()
                p.communicate()
        if base:
            try:
                errors = []
                snapshots = set()
                control_path = base/'state/agentbox/linkagent/control.sock'
                if control_path.exists():
                    import socket
                    with socket.socket(socket.AF_UNIX) as control:
                        control.settimeout(3)
                        control.connect(str(control_path))
                        from validate_uv_links import LINK_PROTOCOL
                        control.sendall(json.dumps({'Version': LINK_PROTOCOL, 'Op': 'stop'}).encode()+b'\n')
                        reply = json.loads(control.makefile('rb').readline())
                        require(not reply.get('Error'), 'cannot stop isolated link agent')
                    with (control_path.parent/'daemon.lock').open() as lock_file:
                        deadline = time.monotonic()+5
                        while True:
                            try:
                                fcntl.flock(lock_file, fcntl.LOCK_EX | fcntl.LOCK_NB)
                                break
                            except BlockingIOError:
                                require(time.monotonic() < deadline, 'isolated link agent did not stop')
                                time.sleep(.05)
                    result['link_agent_cleanup'] = 'passed'
                # Include HOME created before a failed first container start.
                for entry in home_entries():
                    identity = entry.get('identity', {})
                    if identity.get('workspace') in map(str, workspaces):
                        require(identity.get('workspaceId') == entry['id'] and
                                identity.get('profile') == 'default', 'isolated HOME identity mismatch')
                        homes.add(entry['id'])
                # unmanage removes each workspace's containers, snapshot, state
                # and HOME; the direct cleanup below only handles leftovers after
                # a failed or blocked unmanage.
                for ws in workspaces:
                    ab(ws, 'unmanage', ws, '--yes', '--delete-home', check=False)
                for ws in workspaces:
                    snapshots.update(docker('image', 'ls', '-aq', '--filter', 'label=io.agentbox.snapshot=true', '--filter', 'label=agentbox.workspace='+str(ws)).stdout.split())
                    for cid in ids(ws):
                        info = json.loads(docker('inspect', cid).stdout)[0]
                        homes.add(info['Config']['Labels']['agentbox.workspace-id'])
                        if docker('rm', '-f', cid, check=False).returncode:
                            errors.append('container '+cid)
                # The original envstate may still reference removed containers;
                # use fresh isolated state to remove HOME-only leftovers by ID.
                cleanup = base/'cleanup'
                for sub in ('home', 'state', 'cache', 'data', 'config/agentbox'):
                    (cleanup/sub).mkdir(parents=True, exist_ok=True)
                (cleanup/'config/agentbox/config.toml').write_text('[image]\ntag = '+json.dumps(args.image)+'\n')
                env.update(HOME=str(cleanup/'home'), XDG_STATE_HOME=str(cleanup/'state'),
                           XDG_CONFIG_HOME=str(cleanup/'config'), XDG_CACHE_HOME=str(cleanup/'cache'),
                           XDG_DATA_HOME=str(cleanup/'data'))
                remaining = homes & {entry['id'] for entry in home_entries()}
                for home_id in remaining:
                    removed = ab(workspaces[0], 'unmanage', '--id', home_id, '--yes', '--delete-home', check=False)
                    if removed.returncode:
                        errors.append('isolated HOME '+home_id[:12]+': '+removed.stdout+removed.stderr)
                for image in snapshots:
                    # Deleting a child can also delete an untagged parent.
                    if docker('image', 'inspect', image, check=False).returncode == 0 and docker('image', 'rm', image, check=False).returncode:
                        errors.append('isolated snapshot image '+image)
                for ws in workspaces:
                    if ids(ws) or docker('image', 'ls', '-aq', '--filter', 'label=io.agentbox.snapshot=true',
                                         '--filter', 'label=agentbox.workspace='+str(ws)).stdout.split():
                        errors.append('remaining resources for '+str(ws))
                if any(entry['id'] in homes for entry in home_entries()):
                    errors.append('remaining isolated HOME')
                if not volume_existed:
                    if docker('volume', 'rm', 'agentbox-homes-v1', check=False).returncode:
                        errors.append('newly created HOME volume')
                disconnected = False
                if merged:
                    try:
                        merged.stat()
                    except OSError as exc:
                        disconnected = exc.errno == errno.ENOTCONN
                if merged and (os.path.ismount(merged) or disconnected):
                    if run([unmount_bin, '-u', '-z', merged], check=False).returncode:
                        errors.append('isolated FUSE mount')
                if not errors:
                    for ws in workspaces:
                        if base not in ws.parents and ws.name.startswith('abx-i89-cross-'):
                            shutil.rmtree(ws)
                    shutil.rmtree(base)
                    result['cleanup'] = 'passed'
                else:
                    result['cleanup'] = errors
                    result['retained_base'] = str(base)
                    result['status'] = 'failed'
            except Exception as exc:
                result['cleanup'] = 'failed: '+str(exc)
                result['retained_base'] = str(base)
                result['status'] = 'failed'
        print(json.dumps(result, indent=2))
    return 1 if result['status'] == 'failed' else 0


if __name__ == '__main__':
    raise SystemExit(main())
