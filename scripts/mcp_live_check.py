"""Measure real voice inference with synthetic Russian speech, without dialing."""

import asyncio
import json
import time

from mcp_live_audio import FRAME, stream_call


def voiced(data):
    samples = memoryview(data).cast('h')
    return sum(x*x for x in samples) / max(1, len(samples)) > 160**2


class SyntheticModem:
    def __init__(self):
        self.input = asyncio.Queue()
        self.ready = asyncio.Event()
        self.outcome = None
        self.talking = False
        self.last_audio = 0.
        self.first_audio = 0.

    def __aiter__(self):
        return self

    async def __anext__(self):
        return await self.input.get()

    async def send(self, message):
        if isinstance(message, bytes):
            if voiced(message):
                self.last_audio = time.monotonic()
                if self.talking and not self.first_audio:
                    self.first_audio = self.last_audio
        else:
            event = json.loads(message)
            if event.get('type') == 'voice.ready':
                self.ready.set()
            if event.get('type') == 'call.finish':
                self.outcome = event.get('outcome')


async def benchmark(key, synthesize, voice="marin"):
    questions = [('Какого цвета трава?', 'зел'), ('Сколько будет два плюс три?', 'пять'),
                 ('Какой день недели идёт сразу после понедельника?', 'вторник')]
    probes = ['Перечислите пожалуйста все месяцы года по порядку.',
              'Стоп! Скажите только слово лимон.', 'Спасибо, проверка связи прошла. До свидания.']
    clips = []
    for question in [q for q, _ in questions] + probes:
        pcm = await asyncio.to_thread(synthesize, question, 'Milena')
        frames = [pcm[i:i + FRAME].ljust(FRAME, b'\0') for i in range(0, len(pcm), FRAME)]
        while frames and not voiced(frames[-1]):
            frames.pop()
        clips.append(frames)
    modem = SyntheticModem()
    start = {'language': 'Russian', 'task': 'Тест связи. Представься коротко. Отвечай кратко, на просьбу перечислить месяцы перечисли все. Если тебя перебьют, выполни новую просьбу сразу. После сообщения о завершении проверки попрощайся и вызови finish_call через делегирование с подтверждённым результатом проверки.'}
    transcript = ''
    def observe(event):
        nonlocal transcript
        if event.get('type') == 'session.output_transcript.delta':
            transcript += event['delta']
    audio = asyncio.Queue()
    async def clock():
        deadline = time.monotonic()
        while True:
            try:
                frame, sent = audio.get_nowait()
            except asyncio.QueueEmpty:
                frame, sent = bytes(FRAME), None
            await modem.input.put(frame)
            if sent is not None:
                sent.set_result(time.monotonic())
            deadline += .020
            await asyncio.sleep(max(0., deadline - time.monotonic()))
    async def until(condition, seconds):
        async with asyncio.timeout(seconds):
            while not condition():
                if session.done():
                    session.result()
                    raise ValueError('Cloud session ended before the latency check')
                await asyncio.sleep(.02)
    async def speak(frames):
        for i, frame in enumerate(frames):
            receipt = asyncio.get_running_loop().create_future() if i == len(frames)-1 else None
            audio.put_nowait((frame, receipt))
        return await receipt

    session = asyncio.create_task(stream_call(modem, start, key, observe, default_voice=voice))
    ticking = None
    delays = []
    try:
        await until(modem.ready.is_set, 10)
        await modem.input.put(json.dumps({'type':'call.state','state':'connected'}))
        ticking=asyncio.create_task(clock())
        await until(lambda: modem.last_audio > 0 and time.monotonic()-modem.last_audio>.8, 16)
        for frames, (_, expected) in zip(clips, questions):
            transcript = ''
            modem.talking = False
            modem.first_audio = 0.
            end = await speak(frames)
            modem.talking = True
            await until(lambda: modem.first_audio and expected in transcript.casefold(), 12)
            delays.append(round(1000*(modem.first_audio-end)))
            await until(lambda: time.monotonic()-modem.last_audio>.7, 10)
        transcript = ''
        await speak(clips[-3])
        await until(lambda: 'январ' in transcript.casefold() and time.monotonic()-modem.last_audio<.25, 12)
        await speak(clips[-2])
        await until(lambda: 'лимон' in transcript.casefold(), 12)
        await until(lambda: time.monotonic()-modem.last_audio>.7, 10)
        await speak(clips[-1])
        await asyncio.sleep(.7)
        await modem.input.put(json.dumps({'type':'call.state','state':'ended'}))
        await until(lambda: modem.outcome is not None, 12)
        print(json.dumps({'interruptionFollowed': True, 'reportedOutcome': modem.outcome,
                          'syntheticNonPhoneCall':True, 'language':'ru','verifiedReplies':len(delays),
                          'speechEndToFirstVoicedPcmMs':delays, 'frameMs':20}))
    finally:
        if ticking:
            ticking.cancel()
        session.cancel()
        await asyncio.gather(*(t for t in (session,ticking) if t), return_exceptions=True)
