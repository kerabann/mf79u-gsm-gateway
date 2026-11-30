# MCP voice calls and modem administration

Control serves Streamable HTTP at `http://<modem-address>:18080/mcp`. Give an MCP client this URL, a bearer token, and a route to the device. Use encrypted private networking or an HTTPS reverse proxy on untrusted links. Hosted clients that cannot reach private networks or supply bearer authentication require a compatible relay.

[Инструкция для владельца (русский)](MCP-OWNER-RU.md)

## Configure the modem

1. Install the checked overlay using [INSTALL](INSTALL.md). Select an enabled SIP role and a ready operator voice mode. A registered SIP client or PBX is optional.
2. Run `make configure-mcp SERIAL=...`. The provisioner creates separate call, administration and speech-worker tokens. Its configuration lives in a mode-0600 file on the device. The local owner copy is in `private/mcp-client.json`. Distribute only the credential required by each client. Firmware packages exclude credentials.
3. Use `callToken` in an ordinary assistant or `adminToken` in a trusted administration client. An authenticated worker can claim its assigned media session using `workerToken`. The worker credential has no dial or administration tools.

`MCP_ADMIN_ONLY=1` selects administration alone. To enable voice on an existing admin-only installation, set `MCP_ENABLE_VOICE=1` with its original local owner file. The upgrade checks the device config and preserves the admin token. `MCP_REPLACE=1` explicitly rotates tokens. Removing the private device config disables MCP. Device-local `maxCallSeconds` defaults to 480 and accepts 30–1800 seconds.

## Voice workers

The SIM call stays on MF79U. Native owns admission, the ring-only guard, VoWiFi/VoLTE/CS selection and clearing. The SIP process bridges its established PCM2 path to Control through a private mode-0600 sequenced-packet socket. The modem accepts duplex WebSocket media from an authorized peer. Provider credentials stay on that peer.

A text-only MCP client can use a paired worker. Run the following commands on its host with `MCP_URL` set to the reachable modem endpoint. The reference adapters use `uv` and Python. The local adapter also needs macOS speech synthesis, `whisper-cli` and a multilingual whisper.cpp model.

| Worker | Start | Conversation |
| --- | --- | --- |
| Streaming OpenAI Live | `MCP_ENGINE=openai-live make mcp-speech-worker` | The Mac opens a provider session, waits for its audio negotiation, then signals the modem to dial. The voice model takes conversational turns directly over continuous audio. The MCP client starts the call and checks the result. |
| Local speech | `MCP_LANGUAGE=ru WHISPER_MODEL=/path/to/ggml-base.bin make mcp-speech-worker` | The client receives recipient speech with `call_listen` and replies with `call_say`. Audio recognition and synthesis run on the Mac. Turn latency includes the controlling client's response time. |
| Custom voice engine | Implement the media protocol below | A local or hosted voice engine can process raw PCM and report the call outcome. |

For login autostart on macOS, run `make mcp-speech-autostart` with the same engine and network environment while the modem is idle. This creates a per-user LaunchAgent for this checkout. Stop it with `launchctl bootout gui/$(id -u)/local.mf79u.voice-worker`. Use one paired worker per modem for predictable engine selection. The streaming adapter reads `private/openai-voice.key` or `MCP_VOICE_KEY_FILE` on the Mac. It sends the authorized task, language and call audio to OpenAI and requests storage off. It does not send the dialed destination as a field. While the call is live, it streams audio every 20 ms and receives model audio concurrently. The worker uses Responses delegation to summarize the outcome. A stopped worker or unsuccessful voice handshake leaves the number undialed. Worker access requires an awake, reachable host.

## MCP call tools

- `call_start` takes an authorized E.164 destination, unique random `requestId`, task, language, optional greeting and optional provider voice ID. It returns the call ID immediately. Reuse the same request ID after a transport failure. The modem retains 32 opaque receipts across Control restarts and never redials a retained request. A restart loses the in-memory outcome.
- `call_status` accepts the call ID and optional `waitSeconds` up to 20. It returns progress and the autonomous worker's reported outcome when available. A telephone answer or disconnect alone gives no evidence of a booking.
- For an interactive worker, `call_listen` returns up to 16 recent recipient turns, each with a sequence number. Supply the last sequence as `after` and use `waitSeconds` for long polling. `call_say` queues a short utterance with a monotonically increasing sequence. A duplicate of the last identical utterance is idempotent. A queued reply still has to play through the phone.
- `call_hangup` clears this MCP-owned call. Closing the media connection also ends the call. Call audio and text turns are held in memory on the modem.

## Media protocol v1

The paired worker makes a bearer-authenticated `GET /mcp/audio/next`. On 204 it polls again. On 200 it opens the returned same-origin `audioPath` as a WebSocket with its worker bearer. Alternatively pass `voiceMode: "client"` to `call_start` and attach directly to the returned `audioPath` with the MCP client bearer. This direct path needs a client able to open a companion WebSocket. A single peer owns the call. Unclaimed reservations expire after 35 seconds.

1. Control sends a JSON text message with `type: "voice.start"`, `protocol: 1`, `format: "s16le"`, `sampleRate: 16000`, `channels: 1`, `frameSamples: 320`, and the task, language and greeting. Initialize the voice engine before replying with `{"type":"voice.ready"}`. If a nonempty `voice` was requested, the worker must confirm that voice and echo its ID in `voice.ready`. Interactive workers set `interactive: true` on that response.
2. Control dials once and sends `call.state` events for dialing, ringing and connected. After connection, each binary message in either direction carries exactly 640 bytes of mono PCM16LE. Pace outgoing frames at 20 ms. Keep receiving while playing audio.
3. Interactive workers accept `{"type":"voice.speak","text":"…"}` and send recognized speech in `{"type":"voice.transcript","text":"…"}`. Autonomous workers can return `{"type":"call.finish","outcome":"confirmed","summary":"…"}` after the goodbye has played. Other outcomes are `not_confirmed` and `needs_user`. A worker setting `finalizeOnHangup: true` in `voice.ready` receives `call.state` with `state: "ended"` when the recipient hangs up. Control releases the telephone leg immediately and allows up to 12 seconds for the worker to return a final report. Without an explicit outcome, remote hangup after answer is `unknown`.

## Administration

- `device_status`, `settings_get`, `settings_update`, `settings_apply`
  cover the Mobile, SIP, Wi-Fi and Network settings. Updates merge only the
  supplied settings. Apply uses the management API's transactional 90-second
  Wi-Fi/LAN confirmation window. Verify a new management address before
  calling `network_confirm`. Use `network_rollback` to revert the pending change.
- `wifi_scan` lists networks. `telegram_update` configures the Webhooks tab.
- `system_info`, `system_logs`, `ssh_update`, `admin_password_update`,
  `imei_update`, and `device_reboot` use the existing System implementations
  and their validation or operation guards.
- `sms_list` and `sms_action` expose inbox, mark-read, delete and outgoing SMS.
  The credential values in settings reads remain redacted.

Firmware delivery uses the checked overlay and root Makefile workflow. The
existing WebUI keeps its browser authentication.

## Verification

`make test-go` exercises MCP authentication and discovery, transactional settings patches, replay and cancellation, worker isolation, transcript cursors, duplicate speech requests and duplex PCM against a simulated modem. `make test-sip` exercises the compiled ARM gateway with synthetic operator events, exact PCM framing and clearing. `make mcp-speech-check` tests local synthesis and recognition, or, with `MCP_ENGINE=openai-live`, measures the real service using synthetic Russian speech on the worker host without a SIM call.

Hardware verification covered authenticated discovery of 21 tools, bidirectional speech and return to idle VoWiFi. In a synthetic streaming test, six replies began in 1.07–1.39 seconds, measured from the end of the question to the first returned voiced PCM on the Mac. Operator network delay is additional.

## Playback flow control in v0.11.3

A provider can deliver speech faster than the modem's 20 ms playback clock. Earlier Control versions closed the voice socket with `audio_playback_overrun` on a full queue. The earlier Mac worker could exit with `asyncio.QueueFull`, which Control reported as `audio_disconnected`. Both failures can be reproduced with bursts of synthetic PCM.

Control pauses reads from the worker audio channel when 25 frames are buffered. The 20 ms playback clock, return audio, cancellation and radio hangup remain active. A worker finish report is applied once queued speech drains or the recipient hangs up. On the Mac, the streaming adapter waits for space in its 75-frame queue. The receive path from the modem stays active during that wait. Both sides preserve frame order.

`make test-go` covers paced and burst output, ordered delivery, a final report arriving before the audio drains, and recipient hangup during a burst. `make test-mcp-live-audio` exercises the streaming adapter with synthetic provider events, including a slow sender and remote hangup. The guarded Control updater accepts the same `HOST_IP` and `HTTP_PORT` transfer settings as the full installer. On low userdata space it stages compressed Control in device RAM after checking memory for the replacement and rollback copies.
