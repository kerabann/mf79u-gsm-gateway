"""Offline flow control checks for the streaming worker. All audio is synthetic."""
import asyncio
import base64
import json
import unittest
from unittest.mock import patch

import mcp_live_audio as audio


def event(kind, **fields):
    return json.dumps({'type': kind, **fields})


def frame(index):
    return index.to_bytes(2, 'little') * (audio.FRAME // 2)


class Peer:
    def __init__(self):
        self.events = asyncio.Queue()

    def __aiter__(self):
        return self

    async def __anext__(self):
        return await self.events.get()


class Modem(Peer):
    def __init__(self, delay, hangup):
        super().__init__()
        self.frames = []
        self.delay = delay
        self.hangup = hangup
        self.summary = None

    async def send(self, message):
        if isinstance(message, bytes):
            if self.delay and len(self.frames) % 8 == 7:
                await asyncio.sleep(.08)
            self.frames.append(message)
            if self.hangup and len(self.frames) == 1:
                await self.events.put(event('call.state', state='ended'))
            return
        data = json.loads(message)
        if data['type'] == 'voice.ready':
            await self.events.put(event('call.state', state='connected'))
        if data['type'] == 'call.finish':
            self.summary = data['summary']


class Cloud(Peer):
    def __init__(self):
        super().__init__()
        self.connected = asyncio.Event()

    async def __aenter__(self):
        return self

    async def __aexit__(self, *args):
        pass

    async def recv(self):
        return event('session.started', session={'audio': {
            'format': {'type': 'audio/pcm', 'rate': 16000}, 'output': {'voice': 'marin'}}})

    async def finish(self):
        await self.events.put(event('response.event', event={
            'type': 'response.output_item.done', 'item': {
                'type': 'function_call', 'name': 'finish_call', 'call_id': 'fixture',
                'arguments': json.dumps({'outcome': 'confirmed', 'summary': 'Fixture complete.'})}}))

    async def send(self, message):
        kind = json.loads(message)['type']
        if kind == 'session.instructions.append':
            self.connected.set()
        elif kind == 'response.create':
            await self.finish()
        elif kind == 'session.close':
            await self.events.put(event('session.closed'))


class PlaybackTest(unittest.IsolatedAsyncioTestCase):
    async def replay(self, count, *, paced=False, delay=False, hangup=False):
        cloud = Cloud()
        modem = Modem(delay, hangup)
        frames = [frame(i + 1) for i in range(count)]
        async def sender():
            await cloud.connected.wait()
            chunks = frames if paced else [b''.join(frames)]
            deadline = asyncio.get_running_loop().time()
            for chunk in chunks:
                await cloud.events.put(event('session.output_audio.delta',
                                             delta=base64.b64encode(chunk).decode()))
                if paced:
                    deadline += .020
                    await asyncio.sleep(max(0., deadline - asyncio.get_running_loop().time()))
            if not hangup:
                await cloud.finish()

        with patch.object(audio, 'connect', return_value=cloud):
            await asyncio.wait_for(asyncio.gather(sender(), audio.stream_call(modem, {}, 'fixture')), 15)
        self.assertEqual(modem.frames, frames[:1] if hangup else frames)
        self.assertEqual(modem.summary, 'Fixture complete.')

    async def test_paced(self):
        await self.replay(40, paced=True)

    async def test_burst(self):
        await self.replay(110)

    async def test_slow_consumer(self):
        await self.replay(350, paced=True, delay=True)

    async def test_remote_hangup_during_burst(self):
        await self.replay(350, hangup=True)


if __name__ == '__main__':
    unittest.main()
