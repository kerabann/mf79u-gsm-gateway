# /// script
# requires-python = ">=3.11"
# dependencies = ["websockets==15.0.1"]
# ///
"""Local macOS speech adapter for the MF79U binary PCM WebSocket."""

import argparse
import asyncio
from array import array
from collections import deque
import io
import json
import math
import os
from pathlib import Path
import re
import subprocess
import tempfile
import time
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener
import wave

from websockets.asyncio.client import connect
from websockets.exceptions import ConnectionClosed, WebSocketException

from mcp_live_audio import stream_call


FRAME = 640
PROFILES = {
    'ru': ('ru', 'Milena'), 'russian': ('ru', 'Milena'), 'русский': ('ru', 'Milena'),
    'en': ('en', 'Samantha'), 'english': ('en', 'Samantha'),
    'el': ('el', 'Melina'), 'greek': ('el', 'Melina'),
}


def speech(text, voice):
    # say needs a seekable output. Only synthesized speech passes through
    # this private temporary file. Received audio is processed in RAM.
    with tempfile.TemporaryDirectory() as folder:
        path = Path(folder) / 'speech.wav'
        subprocess.run(['say', '-v', voice, '--file-format=WAVE', '--data-format=LEI16@16000',
                        '-o', str(path), '-f', '-'], input=text.encode(), capture_output=True,
                       check=True, timeout=12)
        with wave.open(str(path)) as reader:
            if (reader.getnchannels(), reader.getsampwidth(), reader.getframerate()) != (1, 2, 16000):
                raise ValueError('Unexpected TTS audio format')
            pcm = reader.readframes(reader.getnframes())
    if not pcm or not any(pcm):
        raise ValueError('TTS returned silence')
    return pcm


def recognize(pcm, model, language):
    audio = io.BytesIO()
    with wave.open(audio, 'wb') as writer:
        writer.setparams((1, 2, 16000, 0, 'NONE', 'not compressed'))
        writer.writeframes(pcm)
    job = subprocess.run(['whisper-cli', '-m', str(model), '-l', language, '-nt', '-np',
                          '-otxt', '-of', '-', '-f', '-'], input=audio.getvalue(),
                         capture_output=True, check=True, timeout=15)
    return job.stdout.decode().strip()[:400]


class Segmenter:
    """20 ms frames, a short pre-roll and 400 ms of trailing silence."""
    def __init__(self):
        self.prefix = deque(maxlen=10)
        self.frames = []
        self.quiet = self.voiced = 0
        self.noise = 45.0

    def feed(self, data):
        samples = array('h', data)
        rms = math.sqrt(sum(s * s for s in samples) / len(samples))
        loud = rms > max(120.0, self.noise * 3)
        if not self.frames and not loud:
            self.noise = 0.96 * self.noise + 0.04 * rms
            self.prefix.append(data)
            return
        if not self.frames:
            self.frames.extend(self.prefix)
            self.prefix.clear()
        self.frames.append(data)
        self.quiet = 0 if loud else self.quiet + 1
        self.voiced += int(loud)
        if self.quiet < 20 and len(self.frames) < 500:
            return
        pcm = b''.join(self.frames) if self.voiced >= 8 else None
        self.frames.clear()
        self.quiet = self.voiced = 0
        return pcm


async def handle(ws, args):
    start = json.loads(await asyncio.wait_for(ws.recv(), 5))
    if (start.get('type'), start.get('protocol'), start.get('format'), start.get('sampleRate'),
        start.get('frameSamples'), start.get('channels')) != ('voice.start', 1, 's16le', 16000, 320, 1):
        raise ValueError('Unsupported media contract')
    if args.engine == 'openai-live':
        await stream_call(ws, start, args.key_file.read_text().strip(), default_voice=args.voice or "marin")
        return
    profile = PROFILES.get((start.get('language') or args.language).strip().lower())
    if not profile and not (args.voice and args.asr_language):
        raise ValueError('Configure the requested speech language on the worker')
    language = args.asr_language or profile[0]
    voice = args.voice or profile[1]
    if start.get('voice') and start['voice'] != voice:
        raise ValueError('Requested voice does not match the local speech profile')
    greeting = start.get('greeting')
    if not greeting:
        greeting = {'ru': 'Здравствуйте! Я голосовой помощник, звоню по поручению клиента.',
                    'en': "Hello, I'm a voice assistant calling on behalf of a customer.",
                    'el': 'Καλησπέρα, είμαι ψηφιακός βοηθός και καλώ εκ μέρους ενός πελάτη.'}.get(language)
    if not greeting:
        raise ValueError('Supply a greeting for this language')
    opening = await asyncio.to_thread(speech, greeting, voice)
    await ws.send(json.dumps({'type': 'voice.ready', 'voice': voice, 'interactive': True}))
    phrases = asyncio.Queue(maxsize=4)
    segments = asyncio.Queue(maxsize=6)
    segmenter = Segmenter()

    async def receive():
        async for message in ws:
            if isinstance(message, bytes):
                if len(message) != FRAME:
                    raise ValueError('Unexpected PCM size')
                pcm = segmenter.feed(message)
                if pcm:
                    segments.put_nowait(pcm)
                continue
            event = json.loads(message)
            if event.get('type') == 'call.state' and event.get('state') == 'connected':
                phrases.put_nowait(opening)
            if event.get('type') == 'voice.speak':
                phrases.put_nowait(event['text'])

    async def playback():
        while True:
            phrase = await phrases.get()
            pcm = phrase if isinstance(phrase, bytes) else await asyncio.to_thread(speech, phrase, voice)
            clock = time.monotonic()
            for index in range(0, len(pcm), FRAME):
                await ws.send(pcm[index:index + FRAME].ljust(FRAME, b'\x00'))
                clock = max(time.monotonic(), clock + .020)
                await asyncio.sleep(max(0, clock - time.monotonic()))

    async def transcribe():
        while True:
            text = await asyncio.to_thread(recognize, await segments.get(), args.model, language)
            if text and not re.fullmatch(r'[\[\(].*[\]\)]', text):
                await ws.send(json.dumps({'type': 'voice.transcript', 'text': text}))

    tasks = [asyncio.create_task(fn()) for fn in (receive, playback, transcribe)]
    try:
        done, _ = await asyncio.wait(tasks, return_when=asyncio.FIRST_COMPLETED)
        for task in done:
            task.result()
    finally:
        for task in tasks:
            task.cancel()
        await asyncio.gather(*tasks, return_exceptions=True)


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


async def main(args):
    if args.engine == 'openai-live':
        if not args.key_file.is_file() or args.key_file.stat().st_mode & 0o077:
            raise ValueError('Set a private mode-0600 OpenAI key file on the worker host')
        if args.check:
            from mcp_live_check import benchmark
            await benchmark(args.key_file.read_text().strip(), speech, args.voice or "marin")
            return
    else:
        if not args.model or not args.model.is_file():
            raise ValueError('Set WHISPER_MODEL to a multilingual whisper.cpp model')
        # Verify the decoder and local synthesizer before accepting any call.
        lang, voice = PROFILES.get(args.language.lower(), (args.asr_language, args.voice))
        phrase = {'ru': 'Здравствуйте, вы меня слышите?', 'en': 'Hello, can you hear me?',
                  'el': 'Καλησπέρα, με ακούτε;'}.get(lang, 'Hello')
        check = await asyncio.to_thread(recognize, await asyncio.to_thread(speech, phrase, args.voice or voice),
                                        args.model, args.asr_language or lang)
        if not any(c.isalpha() for c in check):
            raise ValueError('Local speech loopback failed')
        if args.check:
            print('Local speech synthesis and recognition passed.')
            return
    origin = urlsplit(args.url)
    if origin.scheme not in ('http', 'https') or origin.path != '/mcp' or not origin.hostname or origin.username or origin.query or origin.fragment:
        raise ValueError('Supply the modem URL ending in /mcp')
    token = json.loads(args.credentials.read_bytes())['workerToken']
    headers = {'Authorization': 'Bearer ' + token}
    poll = Request(args.url + '/audio/next', headers=headers)
    opener = build_opener(NoRedirect)
    def next_call():
        with opener.open(poll, timeout=18) as response:
            return json.load(response)['audioPath'] if response.status == 200 else None
    print('Speech worker ready.', flush=True)
    while True:
        try:
            path = await asyncio.to_thread(next_call)
            if path is None:
                continue
            if not re.fullmatch(r'/mcp/audio/[0-9a-f]{48}', path):
                raise ValueError('Invalid call path')
            url = ('wss' if origin.scheme == 'https' else 'ws') + '://' + origin.netloc + path
            async with connect(url, additional_headers=headers, open_timeout=5, max_size=8192,
                               proxy=None) as ws:
                await handle(ws, args)
        except (OSError, ValueError, WebSocketException, asyncio.QueueFull, subprocess.SubprocessError, TimeoutError) as err:
            print('Voice connection ended (' + type(err).__name__ + ').', flush=True)
            await asyncio.sleep(2)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--engine', choices=['local', 'openai-live'], default=os.getenv('MCP_ENGINE', 'local'))
    parser.add_argument('--key-file', type=Path, default=Path(os.getenv('MCP_VOICE_KEY_FILE', 'private/openai-voice.key')))
    parser.add_argument('--url', default=os.getenv('MCP_URL', 'http://192.168.0.1:18080/mcp'))
    parser.add_argument('--credentials', type=Path, default=Path('private/mcp-client.json'))
    model = os.getenv('WHISPER_MODEL')
    parser.add_argument('--model', type=Path, default=Path(model) if model else None)
    parser.add_argument('--language', default=os.getenv('MCP_LANGUAGE', 'en'))
    parser.add_argument('--voice', default=os.getenv('MCP_VOICE'))
    parser.add_argument('--asr-language', default=os.getenv('MCP_ASR_LANGUAGE'))
    parser.add_argument('--check', action='store_true')
    asyncio.run(main(parser.parse_args()))
