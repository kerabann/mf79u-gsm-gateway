#!/usr/bin/env python3
"""Exercise the ARM modem SIP process's local MCP call leg without a radio."""
import argparse
from pathlib import Path
import queue
import socket
import stat
import subprocess
import tempfile
import threading
import time


def run(gateway, config):
    host = socket.gethostbyname(socket.gethostname())
    config.write_text(
        "role=SERVER\nextension=100\nextension_password=local-lab-password\n"
        "server=127.0.0.1\nport=5060\ntransport=UDP\nusername=mf79u\n"
        "password=\nrealm=*\nregister=0\nincoming_user=mf79u\nlocal_port=15080\n"
        f"bind={host}\ntrusted_peers=127.0.0.1\n"
        "codecs=OPUS,G722,PCMA,PCMU,G729\nca_file=\nvoice_mode=VOWIFI\nvowifi_uplink=USB\n"
    )
    path = Path('/dev/.mf79u-mcp-voice.sock')
    assert not path.exists()
    child = subprocess.Popen([gateway, '--wideband', '--config', str(config)], text=True,
                             stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    lines = queue.Queue()

    def read_lines():
        for line in child.stdout:
            lines.put(line.rstrip())

    thread = threading.Thread(target=read_lines, daemon=True)
    thread.start()

    def expect(expected):
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline:
            if lines.get(timeout=max(0.1, deadline - time.monotonic())) == expected:
                return
        raise AssertionError(f'missing {expected}')

    def notify(event):
        child.stdin.write(event + '\n')
        child.stdin.flush()

    def connect():
        peer = socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET)
        peer.settimeout(4)
        peer.connect(str(path))
        return peer

    try:
        expect('GATEWAY_LISTENING')
        assert stat.S_IMODE(path.stat().st_mode) == 0o600
        notify('READY')
        expect('GATEWAY_READY')
        dial = b'DIAL +12025550101'
        with connect() as rejected:
            rejected.sendall(dial)
            expect('MCP_DIAL +12025550101')
            notify('MCP_REJECTED')
            assert rejected.recv(640) == b'REJECTED'
        with connect() as active, socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as cellular:
            cellular.bind(('127.0.0.1', 46001))
            cellular.settimeout(4)
            active.sendall(dial)
            expect('MCP_DIAL +12025550101')
            notify('MCP_ACCEPTED')
            assert active.recv(640) == b'DIALING'
            notify('MCP_ALERT')
            assert active.recv(640) == b'RINGING'
            with connect() as concurrent:
                assert concurrent.recv(640) == b'BUSY'
            notify('MCP_CONNECTED')
            assert active.recv(640) == b'CONNECTED'
            down, up = bytes([0x12, 0x34]) * 320, bytes([0x56, 0x78]) * 320
            cellular.sendto(b'PCM2' + down, ('127.0.0.1', 46000))
            assert active.recv(641) == down
            active.sendall(up)
            assert cellular.recv(645) == b'PCM2' + up
        expect('MCP_HANGUP')
        with connect() as clearing:
            assert clearing.recv(640) == b'BUSY'
        notify('MCP_ENDED')
        notify('STATS')
        expect('PCM_STATS received=0 sent=0 received_nonzero=0 sent_nonzero=0')
        with connect() as next_call:
            next_call.sendall(dial)
            expect('MCP_DIAL +12025550101')
            notify('MCP_REJECTED')
            assert next_call.recv(640) == b'REJECTED'
        notify('QUIT')
        child.wait(timeout=5)
        assert child.returncode == 0 and not path.exists()
    finally:
        if child.poll() is None:
            child.kill()
            child.wait()


def main():
    if not Path('/tmp/MF79U_ISOLATED_FIXTURE').exists():
        raise SystemExit('Disposable isolated build container required')
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--gateway', required=True)
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix='mf79u-mcp-bridge-') as temporary:
        run(args.gateway, Path(temporary) / 'gateway.ini')
    print('PASS ARM MCP call leg: private socket, ringing, duplex PCM2, single call, hangup and recovery.')


if __name__ == '__main__':
    main()
