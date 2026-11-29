"""Hardlink acceptance extension for validate-uv-cache-managed.py.

The helper and link agent protocol versions are read from the Go sources of
this checkout, so the checks follow protocol bumps.

No direct writes to the real lower. Only explicitly selected requests and torch
archives may gain temporary links. Every selected file is hashed and audited
after deleting the test environments, including when a check fails.
"""
import hashlib
import grp
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import signal
import socket
import struct
import subprocess
import tempfile
import time
import zipfile

GUEST = '/opt/agentbox/cache/uv/merged'
REPO = Path(__file__).resolve().parents[1]


def go_const(rel, name):
    text = (REPO/rel).read_text()
    m = re.search(r'^const '+name+r' = (\d+)$', text, re.M)
    if not m:
        raise RuntimeError('cannot read '+name+' from '+rel)
    return int(m.group(1))


HELPER_PROTOCOL = go_const('internal/auxfiles/auxfiles.go', 'ProtocolVersion')
LINK_PROTOCOL = go_const('internal/linkagent/protocol.go', 'Protocol')


def validate_upgrade(ctx):
    args, base, env, cfg = (ctx[k] for k in ('args', 'base', 'env', 'cfg'))
    run, docker, ab, current, check = (ctx[k] for k in ('run', 'docker', 'ab', 'current', 'check'))
    config_path = cfg/'config.toml'
    binding = base/'state/agentbox/release/manifest.json.image'
    manifest_path = binding.with_suffix('')
    saved_manifest = manifest_path.read_bytes()
    saved_config, saved_binding = config_path.read_bytes(), binding.read_bytes()
    try:
        config_path.write_text('[image]\ntag = '+json.dumps(args.legacy_image)+'\n')
        image_id = docker('image', 'inspect', '--format', '{{.Id}}', args.legacy_image).stdout.strip()
        binding.write_text(json.dumps({'ref': args.legacy_image, 'id': image_id}))
        if args.legacy_manifest:
            manifest_path.write_bytes(args.legacy_manifest.read_bytes())
        old = []
        for enabled in (False, True):
            ws = base/('legacy-'+str(enabled).lower())
            ws.mkdir()
            ctx['workspaces'].append(ws)
            run([args.legacy_cli.resolve(), 'manage', ws], cwd=ws)
            ctx['grant'](ws, enabled)
            run([args.legacy_cli.resolve(), 'exec', ws, '--', 'true'], cwd=ws)
            info = current(ws)
            old_protocol = docker('exec', info['Id'], '/usr/local/bin/agentbox-exec', '--aux-protocol').stdout.strip()
            check('i18_old_protocol_'+str(enabled), old_protocol.isdigit() and int(old_protocol) < HELPER_PROTOCOL)
            old.append((ws, info['Id'], enabled))
    finally:
        config_path.write_bytes(saved_config)
        binding.write_bytes(saved_binding)
        manifest_path.write_bytes(saved_manifest)
    for ws, cid, enabled in old:
        blocked = run([base/'home/.local/lib/agentbox/bin/claude', '--print', 'cache-check'], cwd=ws, check=False)
        check('i18_old_managed_blocked_'+str(enabled), blocked.returncode != 0 and 'upgrade' in blocked.stderr)
        ab(ws, 'upgrade', ws)
        check('i18_helper_upgrade_without_rebuild_'+str(enabled), current(ws)['Id'] == cid and
              docker('exec', cid, '/usr/local/bin/agentbox-exec', '--aux-protocol').stdout.strip() == str(HELPER_PROTOCOL))
        ctx['managed'](ws)
        output = ctx['guest'](cid, 'cat', '/etc/uv/uv.toml').stdout
        entry = ctx['guest'](cid, 'readlink', '/run/agentbox/ro/tools/bin/uv').stdout.strip()
        check('i18_launcher_config_'+str(enabled), ('agentbox-exec' in entry) == enabled and
              ('link-mode = "hardlink"' in output) == enabled)
        check('i18_uv_runs_after_upgrade_'+str(enabled),
              'uv 0.9.7' in ctx['guest'](cid, 'uv', '--version').stdout)


def validate_broker_protocol(ctx):
    base, ca, wa, env = (ctx[k] for k in ('base', 'ca', 'wa', 'env'))
    guest, check, managed = (ctx[k] for k in ('guest', 'check', 'managed'))
    info = ctx['current'](wa)
    run_dir = Path(next(m['Source'] for m in info['Mounts'] if m['Destination'] == '/run/agentbox'))  # holds uv-link.sock
    # Other workspace calls may retire this workspace's idle broker socket.
    # Re-establish its real wiring before replacing it for this fault probe.
    managed(wa)
    require_socket = run_dir/'uv-link.sock'
    if not require_socket.is_socket():
        raise RuntimeError('managed call did not establish the target broker socket')
    require_socket.unlink()
    fake_socket = socket.socket(socket.AF_UNIX)
    directory_fd = os.open(run_dir, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fake_socket.bind('/proc/self/fd/'+str(directory_fd)+'/uv-link.sock')
    finally:
        os.close(directory_fd)
    fake_socket.listen(1)
    fake_code = '''import socket,json,sys
s=socket.socket(fileno=int(sys.argv[1]));c,_=s.accept();f=c.makefile('rw');f.readline();f.write(json.dumps({'Version':3})+'\\n');f.flush();c.close()
'''
    fake = subprocess.Popen(['/usr/bin/python3', '-c', fake_code, str(fake_socket.fileno())],
                            pass_fds=(fake_socket.fileno(),), env=env)
    try:
        wrong = guest(ca, 'uv', '--version', check=False)
        check('i18_wrong_broker_protocol_prevents_uv', wrong.returncode != 0 and
              'handshake failed' in wrong.stderr and 'uv 0.9.7' not in wrong.stdout)
    finally:
        fake_socket.close()
        fake.wait(timeout=5)
        (run_dir/'uv-link.sock').unlink(missing_ok=True)
    managed(wa)


def audit(archives):
    out = {}
    for root in archives:
        for p in root.rglob('*'):
            if p.is_file() and not p.is_symlink():
                s = p.stat()
                out[str(p)] = [s.st_dev, s.st_ino, s.st_nlink, s.st_size,
                               s.st_mtime_ns, hashlib.sha256(p.read_bytes()).hexdigest()]
    return out


def validate(ctx):
    args, result = ctx['args'], ctx['result']
    check, guest, docker, run, managed, ab = (ctx[k] for k in ('check', 'guest', 'docker', 'run', 'managed', 'ab'))
    ca, wa, lower, base, merged, cache, env = (ctx[k] for k in ('ca', 'wa', 'lower', 'base', 'merged', 'cache', 'env'))
    uv = ctx['uv_bin']
    def require(value, message):
        if not value:
            raise RuntimeError(message)
    check('i9_uv_097', run([uv, '--version']).stdout.split()[1] == '0.9.7')
    check('i11_helper_protocol', docker('exec', ca, '/usr/local/bin/agentbox-exec', '--aux-protocol').stdout.strip() == str(HELPER_PROTOCOL))
    check('i11_listener', docker('exec', ca, '/usr/local/bin/agentbox-exec', '--uv-check').returncode == 0)
    doctor = ab(wa, 'doctor', check=False)
    result['initial_uv_doctor'] = doctor.stdout+doctor.stderr
    print(json.dumps({'doctor_uv': [s for s in (doctor.stdout+doctor.stderr).splitlines()
                                  if ' uv:' in s or ' uv links:' in s or 'link-mode' in s]}), flush=True)
    own_name = ctx['ia']['Name'].lstrip('/')
    check('i8_doctor_link_health', any(own_name in s and 'link agent and container listener available' in s
                                     for s in (doctor.stdout+doctor.stderr).splitlines()))
    check('i8_doctor_override', 'host link-mode is overridden' in doctor.stdout+doctor.stderr)
    if args.hardlink_phase == 'fixtures':
        root = wa/'hardlink-acceptance'
        root.mkdir()
        def shell(code, check=True):
            return guest(ca, 'sh', '-c', code, check=check)
        try:
            fixture_checks(ctx, root, shell)
        finally:
            shell('rm -rf '+shlex.quote(str(root)), check=False)
        result['hardlink_pending'] = ['real-cache and infrastructure checks were not selected in this fixture follow-up']
        return
    archives = []
    sources = {}
    versions = {'requests': '2.34.2', 'torch': '2.9.1'}
    for package in ('requests', 'torch'):
        # This acceptance host's credential-free index and cp313 wheel were
        # identified in I5. Select the actual registry entry, not every archive
        # with the same package/version (the shared cache holds many duplicates).
        directory = lower/'wheels-v5/index/04d06397519f81df'/package
        tag = '2.34.2-py3-none-any' if package == 'requests' else '2.9.1-cp313-cp313-manylinux_2_28_x86_64'
        entries = [p for p in directory.glob(tag+'*') if p.is_symlink()]
        matches = [p.resolve()/package/'__init__.py' for p in entries]
        matches = [p for p in matches if p.is_file() and p.stat().st_uid != os.getuid()]
        require(matches, 'no foreign-owned '+package+' archive')
        sources[package] = matches
        archives.extend(p.parents[1] for p in matches)
    archives = sorted(set(archives))
    baseline = audit(archives)
    result['hardlink_selected_archives'] = [str(p) for p in archives]
    result['hardlink_audited_files'] = len(baseline)
    root = wa/'hardlink-acceptance'
    root.mkdir()
    native_cache = root/'native-cache'
    home_root = None
    installed = []

    def shell(code, check=True):
        return guest(ca, 'sh', '-c', code, check=check)

    def venv(path):
        guest(ca, 'uv', 'venv', '--offline', '--python', '/usr/bin/python3', str(path))
        installed.append(str(path))

    def install(path, package, mode='hardlink'):
        start = time.monotonic()
        p = guest(ca, 'uv', 'pip', 'install', '--offline', '--no-deps', '--link-mode', mode,
                  '--python', str(path)+'/bin/python', package+'=='+versions[package])
        return p, time.monotonic()-start

    def linked(path, package):
        code = ('import pathlib,os,json; p=next(pathlib.Path('+repr(str(path))+').glob("lib/python*/site-packages/'+package+'/__init__.py")); '
                's=p.stat(); print(json.dumps([s.st_dev,s.st_ino,s.st_nlink]))')
        st = json.loads(guest(ca, '/usr/bin/python3', '-c', code).stdout)
        matched = [p for p in sources[package] if [p.stat().st_dev, p.stat().st_ino] == st[:2]]
        result.setdefault('observed_inodes', {})[str(path)] = {
            'installed': st, 'sources': [[str(p), p.stat().st_dev, p.stat().st_ino] for p in sources[package]]}
        check('same_inode_'+Path(str(path)).name, bool(matched) and st[2] > baseline[str(matched[0])][2])
        archive = matched[0].parents[1]
        expected = {str(p.relative_to(archive)): [p.stat().st_dev, p.stat().st_ino]
                    for p in archive.rglob('*') if p.is_file() and not p.is_symlink() and p.name != 'RECORD'}
        manifest = root/('expected-'+Path(str(path)).name+'.json')
        manifest.write_text(json.dumps(expected))
        code = '''import pathlib,json
site=next(pathlib.Path(PATH).glob('lib/python*/site-packages'))
expected=json.loads(pathlib.Path(MANIFEST).read_text())
bad=[]
for rel,want in expected.items():
 p=site/rel
 if not p.is_file(): bad.append(rel+': missing');continue
 s=p.stat()
 if [s.st_dev,s.st_ino]!=want: bad.append(rel+': copied')
print(json.dumps({'files':len(expected),'bad':bad[:10],'failures':len(bad)}))
'''.replace('PATH', repr(str(path))).replace('MANIFEST', repr(str(manifest)))
        comparison = json.loads(guest(ca, '/usr/bin/python3', '-c', code).stdout)
        result.setdefault('all_payload_inode_checks', {})[str(path)] = comparison
        check('all_payload_files_linked_'+Path(str(path)).name, comparison['files'] > 0 and comparison['failures'] == 0)
        return matched[0]

    try:
        # Native uv needs a real filesystem cache. Stage only the selected
        # archive payloads as hardlinks plus copied, private resolver metadata;
        # never give native uv the writable real lower or a FUSE cache.
        (native_cache/'archive-v0').mkdir(parents=True)
        for archive in archives:
            shutil.copytree(archive, native_cache/'archive-v0'/archive.name,
                            copy_function=os.link, symlinks=True)
        for package, version in versions.items():
            for bucket in lower.glob('wheels-v*'):
                for directory in list(bucket.glob('index/*/'+package))+list(bucket.glob('pypi/'+package)):
                    destination = native_cache/directory.relative_to(lower)
                    destination.mkdir(parents=True, exist_ok=True)
                    for file in directory.iterdir():
                        if file.name.startswith(version):
                            if file.is_symlink():
                                (destination/file.name).symlink_to(native_cache/'archive-v0'/file.resolve().name)
                            elif file.is_file():
                                shutil.copy2(file, destination/file.name)
            for bucket in lower.glob('simple-v*'):
                for file in bucket.glob('index/*/'+package+'.rkyv'):
                    target = native_cache/file.relative_to(lower)
                    target.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copy2(file, target)
        p = root/'requests'
        venv(p)
        output, _ = install(p, 'requests')
        check('i12_no_fallback', 'Failed to hardlink' not in output.stderr and 'uv-link:' not in output.stderr)
        src = linked(p, 'requests')
        # Host native uv uses the isolated staged cache on the real filesystem.
        native = root/'native'
        run([uv, '--no-config', '--cache-dir', native_cache, 'venv', '--offline', '--python', '/usr/bin/python3', native])
        run([uv, '--no-config', '--cache-dir', native_cache, 'pip', 'install', '--offline', '--no-deps', '--link-mode', 'hardlink',
             '--index-url', args.index_url, '--python', native/'bin/python', 'requests==2.34.2'])
        native_file = next(native.glob('lib/python*/site-packages/requests/__init__.py'))
        check('i12_host_native_same_inode', os.path.samefile(native_file, src))
        target = root/'symlink-target'
        venv(target)
        link = root/'symlink-env'
        link.symlink_to(target, target_is_directory=True)
        install(link, 'requests')
        linked(target, 'requests')
        nested = root/'nested'
        venv(nested)
        guest(ca, 'uv', 'run', '--offline', '--no-project', '--python', str(p)+'/bin/python',
              'uv', 'pip', 'install', '--offline', '--no-deps', '--python', str(nested)+'/bin/python', 'requests==2.34.2')
        linked(nested, 'requests')
        # A read-only open verifies the sharing boundary; never write to a
        # foreign lower inode even if a permission bug is discovered.
        write_probe = ('import os; p='+repr(str(p))+'; import pathlib; f=next(pathlib.Path(p).glob("lib/python*/site-packages/requests/__init__.py")); '
                       'fd=os.open(f,os.O_WRONLY); os.close(fd)')
        check('i16_venv_cannot_open_lower_for_write', guest(ca, '/usr/bin/python3', '-c', write_probe, check=False).returncode != 0)
        timings = {}
        result['torch_seconds'] = timings
        for mode in ('hardlink', 'copy'):
            path = root/('torch-'+mode)
            venv(path)
            output, elapsed = install(path, 'torch', mode)
            timings[mode] = elapsed
            print(json.dumps({'torch_mode': mode, 'seconds': elapsed}), flush=True)
            if mode == 'hardlink':
                linked(path, 'torch')
                check('i12_torch_no_fallback', 'Failed to hardlink' not in output.stderr and 'uv-link:' not in output.stderr)
        check('i9_hardlink_not_slower_than_copy', timings['hardlink'] <= timings['copy'])
        native_torch = root/'native-torch'
        run([uv, '--no-config', '--cache-dir', native_cache, 'venv', '--offline', '--python', '/usr/bin/python3', native_torch])
        start = time.monotonic()
        # Resolve/install the identical cp313 wheel into an otherwise unused
        # native venv. Do not execute its extension modules on the host's 3.12.
        native_output = run([uv, '--no-config', '--cache-dir', native_cache, 'pip', 'install', '--offline', '--no-deps', '--link-mode', 'hardlink',
                             '--python-version', '3.13', '--index-url', args.index_url,
                             '--python', native_torch/'bin/python', 'torch==2.9.1'])
        result['native_torch_stderr'] = native_output.stderr
        timings['host_native_target_cp313'] = time.monotonic()-start
        linked(native_torch, 'torch')
        # HOME volume target is resolved by the actual container HOME mapping.
        home = shell('printf %s "$HOME"').stdout
        home_root = home+'/abx-hardlink-acceptance'
        venv(home_root)
        install(home_root, 'requests')
        linked(home_root, 'requests')
        outside = '/tmp/abx-hardlink-outside'
        venv(outside)
        output, _ = install(outside, 'requests')
        check('i19_outside_copies_and_warns', 'outside linkable locations' in output.stderr)
        # Direct socket requests must enforce the same host checks.
        request_code = '''import socket,json
s=socket.socket(socket.AF_UNIX);s.connect('/run/agentbox/uv-link.sock')
f=s.makefile('rw');f.write(json.dumps({'Version':LINK_PROTOCOL})+'\\n');f.flush();json.loads(f.readline())
for q in REQUESTS:
 f.write(json.dumps(q)+'\\n');f.flush();print(f.readline().strip())
'''
        rel = str(src.relative_to(lower))
        requests = [dict(Source=rel, Target='/etc/abx-forbidden'),
                    dict(Source=rel, Target=str(root/'..'/'abx-unclean')),
                    dict(Source='../'+rel, Target=str(root/'bad-source')),
                    dict(Source='simple-v0/file', Target=str(root/'bad-layout'))]
        replies = guest(ca, '/usr/bin/python3', '-c', request_code.replace('LINK_PROTOCOL', str(LINK_PROTOCOL)).replace('REQUESTS', repr(requests))).stdout.splitlines()
        check('i16_direct_socket_rejects_paths', len(replies) == len(requests) and all(json.loads(x)['Errno'] != 0 for x in replies))
        # Socket removal must fail an invocation, doctor must report it, and a
        # non-uv managed session must recover it without replacing the container.
        info = ctx['current'](wa)
        run_dir = Path(next(m['Source'] for m in info['Mounts'] if m['Destination'] == '/run/agentbox'))  # holds uv-link.sock
        (run_dir/'uv-link.sock').unlink()
        check('i17_missing_socket_uv_fails', guest(ca, 'uv', '--version', check=False).returncode != 0)
        doctor = ab(wa, 'doctor', check=False)
        check('i17_doctor_missing_socket_fails', doctor.returncode != 0 and 'uv links:' in doctor.stdout+doctor.stderr)
        managed(wa)
        check('i17_managed_recovers_same_container', ctx['current'](wa)['Id'] == ca and guest(ca, 'uv', '--version').returncode == 0)
        # Force an unrepairable registration failure without changing the real
        # lower: replace the isolated data socket name with a directory.
        (run_dir/'uv-link.sock').unlink()
        (run_dir/'uv-link.sock').mkdir()
        managed(wa)
        logs = (base/'state/agentbox/logs/agentbox.jsonl').read_text()
        check('i17_notice_logged_non_uv_session_continues', 'uv-link-unavailable' in logs)
        check('i17_broken_infrastructure_no_uv', guest(ca, 'uv', '--version', check=False).returncode != 0)
        (run_dir/'uv-link.sock').rmdir()
        managed(wa)
        check('i17_next_managed_repairs_socket', guest(ca, 'uv', '--version').returncode == 0)
        validate_broker_protocol(ctx)
        listener_checks(ctx, root)
        ready = root/'running-uv'
        argv = [ctx['docker_bin'], 'exec', ca, '/run/agentbox/ro/tools/bin/uv', 'run', '--offline', '--no-project',
                '--python', str(p)+'/bin/python', 'python', '-c',
                'import pathlib,time;pathlib.Path('+repr(str(ready))+').write_text("ready");time.sleep(60)']
        running = subprocess.Popen(argv, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        ctx['processes'].append(running)
        deadline = time.monotonic()+15
        while not ready.exists() and time.monotonic() < deadline and running.poll() is None:
            time.sleep(.05)
        check('i17_running_uv_ready', ready.exists())
        control = socket.socket(socket.AF_UNIX)
        control.connect(str(base/'state/agentbox/linkagent/control.sock'))
        pid, uid, _ = struct.unpack('3i', control.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
        control.close()
        check('i17_isolated_daemon_identity', uid == os.getuid() and
              os.path.samefile('/proc/'+str(pid)+'/exe', ctx['cli']))
        os.kill(pid, signal.SIGKILL)
        stdout, stderr = running.communicate(timeout=15)
        check('i17_daemon_loss_kills_running_uv', running.returncode != 0 and b'uv-link-unavailable' in stderr)
        fresh = root/'must-not-copy'
        venv_failed = guest(ca, 'uv', 'venv', '--offline', '--python', '/usr/bin/python3', str(fresh), check=False)
        check('i17_after_daemon_loss_no_environment_created', venv_failed.returncode != 0 and not fresh.exists())
        managed(wa)
        check('i17_after_kill_managed_recovers', guest(ca, 'uv', '--version').returncode == 0)
        fixture_checks(ctx, root, shell)
        result['hardlink_pending'] = [] if args.legacy_cli else ['18: previous-protocol existing-container upgrade requires --legacy-cli']
    finally:
        shell('rm -rf '+shlex.quote(str(root))+' /tmp/abx-hardlink-outside'+
              (' '+shlex.quote(home_root) if home_root else ''), check=False)
        check('i9_selected_lower_files_restored', audit(archives) == baseline)


def listener_checks(ctx, root):
    check, guest = ctx['check'], ctx['guest']
    fixture_source = Path(__file__).with_name('uv-foreign-listener.c')
    binary = root/'foreign-listener'
    ctx['run'](['cc', '-O2', '-Wall', '-Wextra', fixture_source, '-o', binary])
    for mode in ('continue', 'error', 'silent', 'close', 'deny'):
        start = time.monotonic()
        # The regular session wrapper supplies a same-executable ancestor that
        # does not supervise seccomp. Only the sentinel can authorize nesting.
        p = guest(ctx['ca'], str(binary), mode, '/run/agentbox/ro/tools/bin/uv', '--version', check=False)
        check('i11_foreign_listener_'+mode, p.returncode != 0 and
              'uv-link-unavailable' in p.stderr and 'uv 0.9.7' not in p.stdout and time.monotonic()-start < 10)
    p = guest(ctx['ca'], str(binary), 'deny', '/usr/local/bin/agentbox-exec', '--uv-check', check=False)
    check('i17_listener_check_reports_seccomp_failure', p.returncode != 0 and 'uv-link-unavailable' in p.stderr)


def fixture_checks(ctx, root, shell):
    """Destructive overlay tests run against a generated private lower only."""
    check, guest, managed = (ctx[k] for k in ('check', 'guest', 'managed'))
    ca, wa, base, cache, merged, env = (ctx[k] for k in ('ca', 'wa', 'base', 'cache', 'merged', 'env'))
    fixture = base/'hardlink-fixture-lower'
    fixture.mkdir()
    wheel = root/'abx_link_probe-1.0-py3-none-any.whl'
    with zipfile.ZipFile(wheel, 'w') as z:
        for name, body in {
            'abx_link_probe.py': 'def main():\n print("link-probe-ok")\n',
            'abx_link_probe_extra.py': 'VALUE=42\n',
            'abx_link_probe-1.0.dist-info/METADATA': 'Metadata-Version: 2.1\nName: abx-link-probe\nVersion: 1.0\n',
            'abx_link_probe-1.0.dist-info/WHEEL': 'Wheel-Version: 1.0\nRoot-Is-Purelib: true\nTag: py3-none-any\n',
            'abx_link_probe-1.0.dist-info/entry_points.txt': '[console_scripts]\nabx-link-probe = abx_link_probe:main\n',
            'abx_link_probe-1.0.dist-info/RECORD': ''}.items():
            z.writestr(name, body)
    real_lower = env['UV_CACHE_DIR']
    installed = root/'fixture-env'
    submounts = []
    cross_lower = None
    try:
        listener_doctor_checks(ctx, root)
        env['UV_CACHE_DIR'] = str(fixture)
        managed(wa)
        guest(ca, 'uv', 'venv', '--offline', '--python', '/usr/bin/python3', str(installed))
        command = ['uv', 'pip', 'install', '--offline', '--python', str(installed)+'/bin/python', str(wheel)]
        def install_fixture():
            shutil.rmtree(installed)
            guest(ca, 'uv', 'venv', '--offline', '--python', '/usr/bin/python3', str(installed))
            return guest(ca, *command)
        def fixture_payloads_linked(archive, expected):
            site = next(installed.glob('lib/python*/site-packages'))
            payloads = [p for p in archive.rglob('*') if p.is_file() and p.name != 'RECORD']
            return bool(payloads) and all(
                (os.path.samefile(upper/p.relative_to(fixture) if (upper/p.relative_to(fixture)).exists() else p,
                                  site/p.relative_to(archive))) == expected
                for p in payloads)
        guest(ca, *command)
        active = json.loads((cache/'active.json').read_text())
        upper = cache/active['lower_id']/'upper'
        source = next(upper.glob('archive-v0/*/abx_link_probe.py'))
        dest = next(installed.glob('lib/python*/site-packages/abx_link_probe.py'))
        check('i13_new_upper_first_install_hardlinks', os.path.samefile(source, dest))
        # uvx/--with destinations stay inside the cache and must copy-up. The
        # lower fixture is still empty at this point; test again after seeding.
        shutil.copytree(merged, fixture, symlinks=True, dirs_exist_ok=True,
                        ignore=shutil.ignore_patterns('.tmp*'))
        ctx['kill_fuse']()
        ctx['run']([ctx['unmount_bin'], '-u', '-z', merged])
        for parent, dirs, _ in os.walk(upper):
            os.chmod(parent, 0o700)
            for name in dirs:
                p = Path(parent)/name
                if not p.is_symlink():
                    p.chmod(0o700)
        shutil.rmtree(upper)
        shutil.rmtree(upper.parent/'work')
        managed(wa)
        source = next(fixture.glob('archive-v0/*/abx_link_probe.py'))
        install_fixture()
        check('i15_fixture_lower_hardlinks', os.path.samefile(source, dest))
        # Run against the still-pure lower before cache-internal temporary
        # environments can legitimately copy-up the package's source files.
        tool = guest(ca, 'uv', 'tool', 'install', '--offline', '--python', '/usr/bin/python3', str(wheel))
        home = shell('printf %s "$HOME"').stdout
        code = 'import pathlib,os,json;p=next(pathlib.Path('+repr(home)+').glob(".local/share/uv/tools/abx-link-probe/lib/python*/site-packages/abx_link_probe.py")); s=p.stat(); print(json.dumps([s.st_dev,s.st_ino]))'
        s = source.stat()
        tool_stat = json.loads(guest(ca, '/usr/bin/python3', '-c', code).stdout)
        ctx['result']['tool_install'] = {'stderr': tool.stderr, 'installed': tool_stat, 'lower': [s.st_dev,s.st_ino]}
        check('i19_tool_install_home_hardlinks', tool_stat == [s.st_dev, s.st_ino])
        guest(ca, 'uv', 'tool', 'uninstall', 'abx-link-probe')
        before = audit([fixture/'archive-v0'])
        x = guest(ca, 'uvx', '--offline', '--python', '/usr/bin/python3', '--from', str(wheel), 'abx-link-probe')
        y = guest(ca, 'uv', 'run', '--offline', '--no-project', '--python', '/usr/bin/python3',
                  '--with', str(wheel), 'abx-link-probe')
        check('i20_temporary_commands_succeed', 'link-probe-ok' in x.stdout and 'link-probe-ok' in y.stdout)
        check('i20_lower_links_and_content_unchanged', before == audit([fixture/'archive-v0']))
        temp_files = list(upper.glob('archive-v0/*/lib/python*/site-packages/abx_link_probe.py'))
        # uv's environment bucket may point at an archive; inspect the whole
        # upper payload but compare inode identity to the seeded package.
        temp_files += list(upper.glob('environments-v*/*/lib/python*/site-packages/abx_link_probe.py'))
        check('i20_temporary_environment_is_full_copy', bool(temp_files) and
              all(not os.path.samefile(p, source) for p in temp_files))
        # A mixed archive remains linkable when every visible member is eligible.
        install_fixture()
        active_sources = [p for layer in (fixture, upper)
                          for p in layer.glob('archive-v0/*/abx_link_probe.py')
                          if os.path.samefile(p, dest)]
        if not active_sources:
            raise RuntimeError('cannot identify the active fixture archive by installed inode')
        active_source = active_sources[0]
        archive_id = active_source.parent.name
        print(json.dumps({'fixture_active_archive': archive_id}), flush=True)
        ctx['kill_fuse']()
        ctx['run']([ctx['unmount_bin'], '-u', '-z', merged])
        new_lower = fixture/'archive-v0'/archive_id
        if active_source.parent != new_lower:
            shutil.copytree(active_source.parent, new_lower, symlinks=True, dirs_exist_ok=True)
        source = new_lower/'abx_link_probe.py'
        upper_archive = upper/source.parent.relative_to(fixture)
        if upper_archive.exists():
            shutil.rmtree(upper_archive)
        upper_archive.mkdir(parents=True)
        shutil.copy2(source, upper_archive/source.name)
        managed(wa)
        p = install_fixture()
        ctx['result']['mixed_archive_stderr'] = p.stderr
        check('i14_mixed_archive_all_members_hardlink',
              'archive inconsistent' not in p.stderr and
              fixture_payloads_linked(source.parent, True))
        # A lower member readable only by the host must reject the whole wheel
        # at its first request, including the otherwise linkable upper member.
        unreadable = source.parent/'abx_link_probe_extra.py'
        unreadable.chmod(0o600)
        st = source.parent.stat()
        os.utime(source.parent, ns=(st.st_atime_ns, st.st_mtime_ns+1_000_000_000))
        p = install_fixture()
        ctx['result']['mixed_unreadable_archive_stderr'] = p.stderr
        check('i14_mixed_unreadable_archive_whole_wheel_copies', 'archive inconsistent' in p.stderr and
              fixture_payloads_linked(source.parent, False))
        unreadable.chmod(0o644)
        st = source.parent.stat()
        os.utime(source.parent, ns=(st.st_atime_ns, st.st_mtime_ns+1_000_000_000))
        # A wholly upper archive is eligible again, and must use upper inodes.
        for p in source.parent.rglob('*'):
            if p.is_file():
                q = merged/p.relative_to(fixture)
                q.parent.mkdir(parents=True, exist_ok=True)
                q.write_bytes(p.read_bytes())
        upper_archive = upper/source.parent.relative_to(fixture)
        us = upper_archive.stat()
        os.utime(upper_archive, ns=(us.st_atime_ns, us.st_mtime_ns+1_000_000_000))
        install_fixture()
        check('i15_upper_shadow_uses_upper_inode', os.path.samefile(upper/source.relative_to(fixture), dest))
        # A new lower archive appearing after mount is visible and linkable via
        # the same registered broker. This is a private, own-user fixture.
        live = fixture/'archive-v0/live-after-mount'
        live.mkdir()
        world_live = root/'live-foreign-owner'
        world_live.mkdir(mode=0o777)
        world_live.chmod(0o777)
        ctx['docker']('exec', '--user', '1000:1000', ca, 'sh', '-c',
                      'umask 000; printf live > '+shlex.quote(str(world_live/'file')))
        os.replace(world_live/'file', live/'file')
        code = 'import os; os.link('+repr(GUEST+'/archive-v0/live-after-mount/file')+','+repr(str(root/'live-link'))+')'
        guest(ca, 'uv', 'run', '--offline', '--no-project', '--python', '/usr/bin/python3', 'python', '-c', code)
        check('i15_live_lower_addition_hardlinks', (live/'file').stat().st_uid != os.getuid() and
              os.path.samefile(live/'file', root/'live-link'))
        # Exercise raw-socket source and destination checks against the product
        # registration, using only private fixture files and directories.
        secret = live/'no-other-read'
        secret.write_text('private')
        secret.chmod(0o600)
        (live/'escape').symlink_to('/etc/passwd')
        (root/'target-escape').symlink_to('/proc', target_is_directory=True)
        requests = [
            {'Source': 'archive-v0/live-after-mount/no-other-read', 'Target': str(root/'unreadable-target')},
            {'Source': 'archive-v0/live-after-mount/escape', 'Target': str(root/'escaped-source')},
            {'Source': 'archive-v0/live-after-mount/file', 'Target': str(root/'target-escape/forbidden')},
            {'Source': 'archive-v0/live-after-mount/file', 'Target': GUEST+'/forbidden-direct'},
        ]
        code = '''import socket,json
s=socket.socket(socket.AF_UNIX);s.connect('/run/agentbox/uv-link.sock');f=s.makefile('rw')
f.write(json.dumps({'Version':LINK_PROTOCOL})+'\\n');f.flush();f.readline()
for q in REQUESTS:
 f.write(json.dumps(q)+'\\n');f.flush();print(f.readline().strip())
'''.replace('LINK_PROTOCOL', str(LINK_PROTOCOL)).replace('REQUESTS', repr(requests))
        responses = guest(ca, '/usr/bin/python3', '-c', code).stdout.splitlines()
        check('i16_raw_socket_permission_symlinks_and_cache_target', len(responses) == len(requests) and
              all(json.loads(p)['Errno'] != 0 for p in responses))
        # Remove all upper shadowing so a host-unlinkable member in lower is
        # observed during a fresh archive preflight.
        # Keep the current wheel metadata: uvx/--with may have selected a new
        # archive since the first seed. Its active id must survive the reset.
        metadata_stage = base/'fixture-metadata-snapshot'
        metadata_stage.mkdir()
        for bucket in merged.iterdir():
            if bucket.is_dir() and bucket.name != 'archive-v0' and not bucket.name.startswith('.tmp'):
                shutil.copytree(bucket, metadata_stage/bucket.name, symlinks=True,
                                ignore=shutil.ignore_patterns('.tmp*'))
        for bucket in metadata_stage.iterdir():
            shutil.rmtree(fixture/bucket.name, ignore_errors=True)
            os.replace(bucket, fixture/bucket.name)
        metadata_stage.rmdir()
        ctx['kill_fuse']()
        ctx['run']([ctx['unmount_bin'], '-u', '-z', merged])
        shutil.rmtree(upper)
        shutil.rmtree(upper.parent/'work')
        world = root/'foreign-owner-fixture'
        world.mkdir(mode=0o777)
        world.chmod(0o777)
        ctx['docker']('exec', '--user', '1000:1000', ca, 'sh', '-c',
                      'umask 022; printf "VALUE=42\\n" > '+shlex.quote(str(world/'extra.py'))+
                      '; chmod 444 '+shlex.quote(str(world/'extra.py')))
        extra = source.parent/'abx_link_probe_extra.py'
        os.replace(world/'extra.py', extra)
        check('i14_foreign_member_host_not_writable', extra.stat().st_uid != os.getuid() and
              not os.access(extra, os.W_OK))
        s = source.parent.stat()
        os.utime(source.parent, ns=(s.st_atime_ns, s.st_mtime_ns+1_000_000_000))
        managed(wa)
        p = install_fixture()
        ctx['result']['mixed_owner_stderr'] = p.stderr
        ctx['result']['mixed_owner_sources'] = {
            'member': [str(extra), extra.stat().st_uid, oct(extra.stat().st_mode), os.access(extra, os.W_OK)],
            'installed_origins': [str(p) for layer in (fixture, upper)
                                  for p in layer.glob('archive-v0/*/abx_link_probe.py')
                                  if os.path.samefile(p, dest)]}

        check('i14_mixed_owner_whole_wheel_copies', extra.stat().st_uid != os.getuid() and
              'archive inconsistent' in p.stderr and
              fixture_payloads_linked(source.parent, False))
        # Restore an eligible archive before dataset tests, so their copy
        # fallback cannot be explained by the preceding foreign-owner fixture.
        extra.unlink()
        extra.write_text('VALUE=42\n')
        extra.chmod(0o644)
        st = source.parent.stat()
        os.utime(source.parent, ns=(st.st_atime_ns, st.st_mtime_ns+1_000_000_000))
        install_fixture()
        check('i14_restored_archive_all_payloads_hardlink', fixture_payloads_linked(source.parent, True))
        cross = Path(tempfile.mkdtemp(prefix='abx-i89-cross-', dir='/tmp'))
        ctx['workspaces'].append(cross)
        # A host FUSE submount exists before Docker binds this workspace, so
        # the real managed container receives a nested mount too. The broker
        # must refuse crossing it even though the workspace itself is allowed.
        nested = cross/'nested-mount'
        nested.mkdir()
        mount_state = base/'nested-mount-state'
        for sub in ('lower', 'upper', 'work'):
            (mount_state/sub).mkdir(parents=True, exist_ok=True)
        (mount_state/'lower/marker').write_text('nested')
        mount = subprocess.Popen([ctx['fuse_bin'], '-f', '-o',
                                  'lowerdir='+str(mount_state/'lower')+',upperdir='+str(mount_state/'upper')+
                                  ',workdir='+str(mount_state/'work')+',timeout=0,squash_to_uid='+str(os.getuid())+
                                  ',squash_to_gid='+str(os.getgid()), str(nested)],
                                 env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        submounts.append((nested, mount))
        deadline = time.monotonic()+5
        while not os.path.ismount(nested) and time.monotonic() < deadline and mount.poll() is None:
            time.sleep(.05)
        check('i16_host_nested_mount_ready', os.path.ismount(nested))
        # FUSE can present a private directory with a real foreign uid and the
        # host supplementary gid, without requiring chown of a foreign inode.
        group_dir = base/'supplementary-group-target'
        group_dir.mkdir()
        group_state = base/'group-mount-state'
        for sub in ('lower', 'upper', 'work'):
            (group_state/sub).mkdir(parents=True, exist_ok=True)
        (group_state/'lower').chmod(0o770)
        group_gid = grp.getgrnam('cistusers').gr_gid
        group_mount = subprocess.Popen([ctx['fuse_bin'], '-f', '-o',
                                       'lowerdir='+str(group_state/'lower')+',upperdir='+str(group_state/'upper')+
                                       ',workdir='+str(group_state/'work')+',timeout=0,squash_to_uid=1000'+
                                       ',squash_to_gid='+str(group_gid), str(group_dir)],
                                      env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        submounts.append((group_dir, group_mount))
        deadline = time.monotonic()+5
        while not os.path.ismount(group_dir) and time.monotonic() < deadline and group_mount.poll() is None:
            time.sleep(.05)
        gs = group_dir.stat()
        check('i16_actual_supplementary_group_fixture', os.path.ismount(group_dir) and
              gs.st_uid != os.getuid() and gs.st_gid == group_gid and os.access(group_dir, os.W_OK))
        (group_dir/'host-probe').write_text('host can write via supplementary group')
        (group_dir/'host-probe').unlink()
        shutil.copy2(wheel, cross/wheel.name)
        ctx['ab'](cross, 'manage', cross)
        ctx['grant'](cross, True)
        grant_file = next(p for p in (ctx['cfg']/'workspaces').glob('*.toml') if json.dumps(str(cross)) in p.read_text())
        with grant_file.open('a') as f:
            f.write('\n[[mount]]\npath = '+json.dumps(str(group_dir))+'\nmode = "rw"\n')
        ctx['ab'](cross, 'exec', cross, '--', 'true')
        cc = ctx['current'](cross)['Id']
        check('i16_container_receives_nested_mount', guest(cc, 'cat', str(nested/'marker')).stdout == 'nested')
        safe = fixture/'archive-v0/safe'
        safe.mkdir()
        (safe/'file').write_text('safe')
        query = {'Source': 'archive-v0/safe/file', 'Target': str(nested/'forbidden-link')}
        request = '''import socket,json
s=socket.socket(socket.AF_UNIX);s.connect('/run/agentbox/uv-link.sock');f=s.makefile('rw');f.write(json.dumps({'Version':LINK_PROTOCOL})+'\\n');f.flush();f.readline();f.write(json.dumps(QUERY)+'\\n');f.flush();print(f.readline())
'''.replace('LINK_PROTOCOL', str(LINK_PROTOCOL)).replace('QUERY', repr(query))
        answer = json.loads(guest(cc, '/usr/bin/python3', '-c', request).stdout)
        check('i16_nested_host_mount_link_refused', answer['Errno'] == 18 and not (nested/'forbidden-link').exists())
        group_query = {'Source': 'archive-v0/safe/file', 'Target': str(group_dir/'forbidden')}
        group_request = request.replace(repr(query), repr(group_query))
        answer = json.loads(guest(cc, '/usr/bin/python3', '-c', group_request).stdout)
        check('i16_supplementary_group_target_refused', answer['Errno'] in (1, 13) and not (group_dir/'forbidden').exists())
        guest(cc, 'uv', 'venv', '--offline', '--python', '/usr/bin/python3', str(cross/'env'))
        copied = guest(cc, 'uv', 'pip', 'install', '--offline', '--python', str(cross/'env/bin/python'), str(cross/wheel.name))
        cross_file = next((cross/'env').glob('lib/python*/site-packages/abx_link_probe.py'))
        candidates = list(upper.glob('archive-v0/*/abx_link_probe.py'))
        check('i13_cross_filesystem_upper_whole_wheel_copies',
              cross.stat().st_dev != upper.stat().st_dev and 'archive inconsistent' in copied.stderr and
              all(not os.path.samefile(cross_file, p) for p in candidates))
        doctor = ctx['ab'](cross, 'doctor', check=False)
        check('i8_doctor_dataset_warning', 'different filesystems/datasets' in doctor.stdout+doctor.stderr)
        check('i8_doctor_recent_container_failures', 'recent link failure:' in doctor.stdout+doctor.stderr and
              str(nested/'forbidden-link') in doctor.stdout+doctor.stderr)
        # The daemon's HOME volume naturally lives on /home. Move this tiny
        # private lower to /tmp to exercise a real different-dataset HOME target
        # without moving Docker state or touching any real shared-cache entry.
        cross_lower = Path(tempfile.mkdtemp(prefix='abx-i89-cross-cache-', dir='/tmp'))
        shutil.copytree(fixture, cross_lower, symlinks=True, dirs_exist_ok=True)
        env['UV_CACHE_DIR'] = str(cross_lower)
        managed(wa)
        home_target = home+'/abx-cross-dataset-home'
        guest(ca, 'uv', 'venv', '--offline', '--python', '/usr/bin/python3', home_target)
        try:
            output = guest(ca, 'uv', 'pip', 'install', '--offline', '--python', home_target+'/bin/python', str(wheel))
            check('i19_cross_dataset_home_copies', cross_lower.stat().st_dev != base.stat().st_dev and
                  'archive inconsistent' in output.stderr)
        finally:
            shell('rm -rf '+shlex.quote(home_target))
    finally:
        for mountpoint, process in reversed(submounts):
            ctx['run']([ctx['unmount_bin'], '-u', '-z', mountpoint], check=False)
            process.terminate()
            process.wait(timeout=5)
        env['UV_CACHE_DIR'] = real_lower
        managed(wa)
        managed(ctx['wb'])
        if cross_lower:
            shutil.rmtree(cross_lower)


def listener_doctor_checks(ctx, root):
    """Deny seccomp only below the isolated container's real helper.

    The temporary wrapper preserves argv[0] and executes the product helper;
    it changes no host or Docker-wide policy. Restore it even after a failure.
    """
    ca, wa = ctx['ca'], ctx['wa']
    docker, check = ctx['docker'], ctx['check']
    binary = root/'unavailable-helper'
    ctx['run'](['cc', '-O2', '-Wall', '-Wextra', '-DUV_HELPER_WRAPPER',
                Path(__file__).with_name('uv-foreign-listener.c'), '-o', binary])
    docker('exec', ca, 'cp', '/usr/local/bin/agentbox-exec', '/usr/local/bin/agentbox-exec-real')
    docker('cp', str(binary), ca+':/usr/local/bin/agentbox-exec')
    own_name = ctx['ia']['Name'].lstrip('/')
    try:
        doctor = ctx['ab'](wa, 'doctor', check=False)
        output = doctor.stdout+doctor.stderr
        ctx['result']['unavailable_listener_doctor'] = output
        check('i17_doctor_listener_failure', doctor.returncode != 0 and any(
            own_name in line and 'uv links:' in line and 'operation not permitted' in line
            for line in output.splitlines()))
        check('i17_real_uv_listener_failure', ctx['guest'](ca, 'uv', '--version', check=False).returncode != 0)
        ctx['managed'](wa)
        logs = (ctx['base']/'state/agentbox/logs/agentbox.jsonl').read_text()
        check('i17_unavailable_listener_notice_non_uv_continues', 'uv-link-unavailable' in logs)
    finally:
        docker('exec', ca, 'cp', '/usr/local/bin/agentbox-exec-real', '/usr/local/bin/agentbox-exec')
        docker('exec', ca, 'rm', '/usr/local/bin/agentbox-exec-real')
        ctx['managed'](wa)
    check('i17_listener_policy_restored', ctx['guest'](ca, 'uv', '--version').returncode == 0)
