"""Install the selected worker as a per-user macOS LaunchAgent."""
import os
from pathlib import Path
import plistlib
import shutil
import subprocess
import sys
import tempfile
import time

if sys.platform != 'darwin':
    raise SystemExit('This autostart target requires macOS.')
root = Path(__file__).resolve().parents[1]
label = 'local.mf79u.voice-worker'
domain = 'gui/' + str(os.getuid())
uv = shutil.which('uv')
if not uv:
    raise SystemExit('Install uv before configuring the worker.')
engine = os.environ.get('MCP_ENGINE', 'local')
if engine not in ('openai-live', 'local'):
    raise SystemExit('Unknown MCP_ENGINE.')
if not (root / 'private/mcp-client.json').is_file():
    raise SystemExit('Provision the modem credentials first.')
env = {k: os.environ[k] for k in ('MCP_URL', 'MCP_VOICE_KEY_FILE', 'MCP_LANGUAGE',
       'MCP_VOICE', 'MCP_ASR_LANGUAGE', 'WHISPER_MODEL') if os.environ.get(k)}
env['MCP_ENGINE'] = engine
env['PATH'] = ':'.join(dict.fromkeys([str(Path(uv).parent), '/opt/homebrew/bin', '/usr/local/bin', '/usr/bin', '/bin']))
if engine == 'openai-live':
    key = root / env.get('MCP_VOICE_KEY_FILE', 'private/openai-voice.key')
    if not key.is_file() or key.stat().st_mode & 0o077:
        raise SystemExit('Provide a private OpenAI key file.')
elif not Path(env.get('WHISPER_MODEL', '')).is_file():
    raise SystemExit('Provide WHISPER_MODEL for a local worker.')
agents = Path.home() / 'Library/LaunchAgents'
agents.mkdir(exist_ok=True, parents=True)
dest = agents / (label + '.plist')
job = {'Label': label, 'ProgramArguments': [uv, 'run', '--script', str(root / 'scripts/mcp-speech-worker.py')],
       'WorkingDirectory': str(root), 'EnvironmentVariables': env, 'RunAtLoad': True,
       'KeepAlive': True, 'ThrottleInterval': 10,
       'StandardOutPath': str(root / 'reports/mcp-worker.log'),
       'StandardErrorPath': str(root / 'reports/mcp-worker.err')}
(root / 'reports').mkdir(exist_ok=True)
previous = plistlib.loads(dest.read_bytes()) if dest.exists() else {}
if previous and previous.get('WorkingDirectory') != str(root):
    raise SystemExit('This LaunchAgent belongs to a different checkout.')
service = domain + '/' + label
running = subprocess.run(['launchctl', 'print', service], capture_output=True).returncode == 0
if running and previous == job:
    subprocess.run(['launchctl', 'kickstart', '-k', service], check=True)
else:
    with tempfile.NamedTemporaryFile(dir=agents, delete=False) as f:
        stage = Path(f.name)
        plistlib.dump(job, f)
    stage.replace(dest)
    if running:
        subprocess.run(['launchctl', 'bootout', service], check=True)
    for attempt in range(10):
        result = subprocess.run(['launchctl', 'bootstrap', domain, str(dest)], capture_output=True)
        if result.returncode == 0:
            break
        if result.returncode != 5 or attempt == 9:
            raise SystemExit('LaunchAgent bootstrap failed: ' + result.stderr.decode().strip())
        time.sleep(.5)
print('Installed login worker for ' + engine + '.')
