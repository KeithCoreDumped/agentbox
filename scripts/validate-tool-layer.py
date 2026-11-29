#!/usr/bin/env python3
"""Isolated offline tool/config acceptance: validate-tool-layer.py CLI IMAGE.

Uses generated native CLI fixtures and the host uv binary, without credentials.
Only temporary state, uniquely labelled containers and its HOME entry are removed.
"""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile

p = argparse.ArgumentParser(description=__doc__)
p.add_argument('cli')
p.add_argument('image')
a = p.parse_args()
cli = str(Path(a.cli).resolve())
base = Path(tempfile.mkdtemp(prefix='agentbox-tool-validation-'))
ws, home, bindir = [base / x for x in ('workspace', 'home', 'bin')]
for path in (ws, home, bindir):
    path.mkdir()
uv = shutil.which('uv')
assert uv, 'host uv required for real package config acceptance'
for tool in ('docker', 'uv', 'uvx'):
    source = shutil.which(tool)
    if source:
        (bindir / tool).symlink_to(source)
env = dict(os.environ, HOME=str(home), XDG_STATE_HOME=str(base / 'state'),
           XDG_CONFIG_HOME=str(base / 'config'), XDG_DATA_HOME=str(base / 'data'),
           XDG_CACHE_HOME=str(base / 'cache'), PATH=str(bindir)+':/usr/bin:/bin',
           DOCKER_CONFIG=os.environ.get('DOCKER_CONFIG', str(Path.home()/'.docker')))
for key in list(env):
    if key.startswith(('ANTHROPIC_', 'CODEX_', 'GROK_', 'XAI_', 'AIONUI_', 'UV_', 'PIP_')):
        env.pop(key)
config = base / 'config' / 'agentbox'
config.mkdir(parents=True)
(config/'config.toml').write_text('[image]\ntag = '+json.dumps(a.image)+'\n')
uvconfig = base/'config'/'uv'/'uv.toml'
uvconfig.parent.mkdir()
uvconfig.write_text('index-url = "https://pypi.org/simple"\ncache-dir = "/not-the-guest-cache"\n')
pipconfig = base/'config'/'pip'/'pip.conf'
pipconfig.parent.mkdir()
pipconfig.write_text('[global]\nindex-url = https://pypi.org/simple\ncache-dir = /must-be-omitted\n')
shim = home/'.local'/'lib'/'agentbox'/'bin'
shim.mkdir(parents=True)
for tool in ('claude', 'codex', 'grok'):
    (shim/tool).symlink_to(cli)
env['PATH'] = str(shim)+':'+env['PATH']


def run(argv, check=True):
    result = subprocess.run([str(x) for x in argv], cwd=ws, env=env,
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if check and result.returncode:
        raise RuntimeError(f'{argv}: exit {result.returncode}\n{result.stderr.decode()}')
    return result


def docker(*args, **kwargs):
    return run(['docker', *args], **kwargs)


def ab(*args, **kwargs):
    return run([cli, *args], **kwargs)


def fixture(version):
    source = base/'fixture.c'
    source.write_text('#include <stdio.h>\n#include <string.h>\n#include <unistd.h>\nint main(int argc,char **argv){puts("'+version+' fixture");fflush(stdout);for(int i=1;i<argc;i++)if(!strcmp(argv[i],"--hold"))sleep(6);return 0;}\n')
    staged = base/'native-new'
    run(['/usr/bin/cc', source, '-o', staged])
    for name in ('claude', 'codex', 'grok', 'gh'):
        tmp = bindir/(name+'.new')
        shutil.copyfile(staged, tmp)
        tmp.chmod(0o755)
        os.replace(tmp, bindir/name)


def guest(script):
    return docker('exec', cid, '/usr/local/bin/agentbox-exec', '--', 'sh', '-c', script).stdout.decode()


cid = None
workspace_id = None
old = None
volume_existed = docker('volume', 'inspect', 'agentbox-homes-v1', check=False).returncode == 0
try:
    fixture('1.0.0')
    ab('manage', ws)
    ab('exec', ws, '--', 'true')
    ids = docker('ps', '-aq', '--filter', 'label=agentbox.workspace='+str(ws)).stdout.decode().split()
    assert len(ids) == 1, ids
    cid = ids[0]
    info = json.loads(docker('inspect', cid).stdout)[0]
    workspace_id = info['Config']['Labels']['agentbox.workspace-id']
    assert '1.0.0 fixture' in guest('claude --version')
    assert guest('uv --version').strip() == run([bindir/'uv', '--version']).stdout.decode().strip()
    assert guest('cat /etc/uv/uv.toml').find('/not-the-guest-cache') < 0
    assert guest('python3 -m pip config --global get global.index-url').strip() == 'https://pypi.org/simple'
    assert '/must-be-omitted' not in guest('cat /etc/pip.conf')
    print('PASS first creation initializes tools and generated uv/pip configuration')
    for sub in ('.local/share/claude', '.codex/packages', '.grok/downloads'):
        guest('if touch "$HOME/'+sub+'/forbidden" 2>/dev/null; then exit 1; fi')
    print('PASS updater destinations reject writes')
    old = subprocess.Popen([str(shim/'claude'), '--print', '--hold'], cwd=ws, env=env,
                           stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    assert old.stdout.readline().decode().strip() == '1.0.0 fixture'
    fixture('2.0.0')
    uvconfig.write_text('index-url = "https://pypi.example.invalid/simple"\n')
    pipconfig.write_text('[global]\nindex-url = https://pip.example.invalid/simple\n')
    result = run([shim/'claude', '--print', 'fixture'])
    assert '2.0.0 fixture' in result.stdout.decode(), result.stdout
    ids = docker('ps', '-aq', '--filter', 'label=agentbox.workspace='+str(ws)).stdout.decode().split()
    assert ids == [cid], ids
    assert '2.0.0 fixture' in guest('claude --version')
    assert 'https://pypi.example.invalid/simple' in guest('cat /etc/uv/uv.toml')
    assert guest('python3 -m pip config --global get global.index-url').strip() == 'https://pip.example.invalid/simple'
    assert run([shim/'claude', '--version']).stdout.decode().strip() == '2.0.0 fixture'
    # Publishing 3.0.0 keeps only current and previous; the running 1.0.0
    # process survives the deletion of its version directory.
    fixture('3.0.0')
    assert '3.0.0 fixture' in run([shim/'claude', '--print', 'fixture']).stdout.decode()
    tools_claude = base/'data'/'agentbox'/'tools'/'claude'
    assert not list(tools_claude.glob('1.0.0-*'))
    assert sorted(p.name.split('-')[0] for p in tools_claude.glob('[0-9]*')) == ['2.0.0', '3.0.0']
    assert old.wait(timeout=15) == 0
    (bindir/'grok').unlink()
    run([shim/'claude', '--print', 'fixture'])
    guest('if command -v grok; then exit 1; fi')
    print('PASS host upgrade/config refresh/removal without recreation; publish-time replacement keeps running versions')
    # A container must not redirect generated host writes outside its RunDir.
    sentinel = base/'sentinel'
    sentinel.mkdir()
    (sentinel/'safe').write_text('unchanged')
    runtime = Path(next(m['Source'] for m in info['Mounts'] if m['Destination'] == '/run/agentbox/ro'))
    shutil.rmtree(runtime/'tools'/'bin')
    (runtime/'tools'/'bin').symlink_to(sentinel)
    denied = run([shim/'claude', '--print', 'fixture'], check=False)
    assert denied.returncode != 0
    assert list(sentinel.iterdir()) == [sentinel/'safe']
    assert (sentinel/'safe').read_text() == 'unchanged'
    print('PASS container-controlled RunDir symlink cannot redirect host tool writes')
finally:
    if old and old.poll() is None:
        old.terminate()
        try:
            old.wait(timeout=10)
        except subprocess.TimeoutExpired:
            old.kill()
    # unmanage removes this workspace's container, snapshot, grant, state, run
    # directories and (with --delete-home) HOME; direct cleanup below only
    # handles leftovers after a failed or blocked unmanage.
    unmanaged = ab('unmanage', ws, '--yes', '--delete-home', check=False).returncode == 0
    ids = docker('ps', '-aq', '--filter', 'label=agentbox.workspace='+str(ws), check=False).stdout.decode().split()
    for item in ids:
        docker('rm', '-f', item, check=False)
    home_removed = True
    if not unmanaged and workspace_id:
        # Containers were removed directly, so the isolated state may still point
        # at a deleted container; drop it and remove the HOME-only leftover by ID.
        shutil.rmtree(base / 'state', ignore_errors=True)
        home_removed = ab('unmanage', '--id', workspace_id, '--yes', '--delete-home', check=False).returncode == 0
    if not volume_existed:
        docker('volume', 'rm', 'agentbox-homes-v1', check=False)
    shutil.rmtree(base)
    if not home_removed:
        raise SystemExit('cleanup failed: isolated HOME ' + workspace_id[:12] + ' remains in agentbox-homes-v1')
