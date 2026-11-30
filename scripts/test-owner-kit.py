"""Smoke-test the prebuilt release in an empty directory without device access."""
from pathlib import Path
import os
import subprocess
import sys
import tempfile
import zipfile

from package import OWNER_ZIP, ROOT

with tempfile.TemporaryDirectory(prefix='mf79u-owner-') as tmp:
    kit = Path(tmp) / 'Owner Kit'
    with zipfile.ZipFile(ROOT / 'dist' / OWNER_ZIP) as archive:
        archive.extractall(kit)
    env = dict(os.environ, PACKAGE='dist/mf79u-gateway.tar.gz')
    subprocess.run(['make', 'overlay-check'], cwd=kit, env=env, check=True)
    subprocess.run([sys.executable, 'scripts/device.py', '--help'], cwd=kit, check=True,
                   stdout=subprocess.DEVNULL)
    # A release plan imports the B03 startup helper on demand. A read sentinel
    # stops the plan at its first device operation after that import.
    probe = """
from unittest.mock import patch
import device
with patch.object(device, 'read', side_effect=InterruptedError) as read:
    try:
        device.root_policy({})
    except InterruptedError:
        read.assert_called_once_with('/etc/rc')
    else:
        raise AssertionError('Expected the installer to inspect the B03 startup file')
"""
    subprocess.run([sys.executable, '-c', probe], cwd=kit / 'scripts', check=True)
    print('PASS standalone owner ZIP: overlay integrity, installer imports and startup preflight.')
