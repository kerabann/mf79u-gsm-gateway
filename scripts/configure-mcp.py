"""Provision MF79U's optional MCP endpoint through the selected ADB transport."""

import hashlib
import json
import os
from pathlib import Path
import secrets
import shlex
import subprocess
import tempfile


def main():
    admin_only = os.environ.get('MCP_ADMIN_ONLY') == '1'
    replace = os.environ.get('MCP_REPLACE') == '1'
    adb = [os.environ.get('ADB', 'adb')]
    cfg = {'adminToken': secrets.token_urlsafe(32)}
    if not admin_only:
        cfg.update(callToken=secrets.token_urlsafe(32), workerToken=secrets.token_urlsafe(32))

    private = Path('private')
    private.mkdir(mode=0o700, exist_ok=True)
    credentials = private / 'mcp-client.json'
    upgrade_digest = None
    if credentials.exists() and os.environ.get('MCP_ENABLE_VOICE') == '1' and not replace and not admin_only:
        previous = json.loads(credentials.read_text())
        if set(previous) != {'adminToken'}:
            raise SystemExit('MCP_ENABLE_VOICE requires an existing admin-only setup.')
        cfg.update(previous)
        upgrade_digest = hashlib.md5((json.dumps(previous) + '\n').encode()).hexdigest()
    if credentials.exists() and not replace and not upgrade_digest:
        raise SystemExit('Local client credentials already exist. Use MCP_REPLACE=1 to rotate both tokens.')
    client = {key: value for key, value in cfg.items() if key.endswith('Token')}
    with tempfile.NamedTemporaryFile('w', prefix='.mcp-', dir=private, delete=False) as handle:
        staging = Path(handle.name)
        json.dump(client, handle)
        handle.write('\n')
        handle.flush()
        os.fsync(handle.fileno())

    # ADB sync works with B03's legacy adbd, which only supports a PTY for
    # shell input. Keep the key in mode-0600 stages and out of all arguments.
    device_stage = '/mnt/userdata/mf79u/.mcp-voice-' + secrets.token_hex(12)
    target = '/mnt/userdata/mf79u/mcp-voice.json'
    remote = 'set -e; test -x /mnt/userdata/mf79u/.mf79u-control; '
    if upgrade_digest:
        remote += f'test "$(md5sum {target} | cut -d " " -f 1)" = {upgrade_digest}; '
    elif not replace:
        remote += f'test ! -e {target}; '
    remote += f'chmod 600 {shlex.quote(device_stage)}; mv -f {shlex.quote(device_stage)} {target}; sync; echo MF79U_MCP_CONFIGURED'
    device_file = None
    try:
        with tempfile.NamedTemporaryFile('w', prefix='mf79u-secret-', delete=False) as handle:
            device_file = Path(handle.name)
            json.dump(cfg, handle)
            handle.write('\n')
        pushed = subprocess.run(adb + ['push', str(device_file), device_stage],
                                capture_output=True, timeout=25)
        if pushed.returncode != 0:
            raise SystemExit('ADB could not transfer the private configuration.')
        result = subprocess.run(adb + ['shell', remote], capture_output=True, text=True, timeout=25)
        if result.returncode != 0 or 'MF79U_MCP_CONFIGURED' not in result.stdout.splitlines():
            raise SystemExit('Provisioning was unconfirmed. Existing configuration requires MCP_REPLACE=1.')
        staging.replace(credentials)
    finally:
        staging.unlink(missing_ok=True)
        if device_file is not None:
            device_file.unlink(missing_ok=True)
        try:
            subprocess.run(adb + ['shell', 'rm -f ' + shlex.quote(device_stage)],
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=10)
        except subprocess.TimeoutExpired:
            pass
    print('MCP configured. Client tokens are in private/mcp-client.json (mode 0600).')


if __name__ == '__main__':
    main()
