# Five-minute call limit: diagnosis and removal, 2026-10-31

## Removal requested after diagnosis

The owner authorized removal, GitHub publication and modem installation.
The unconditional timer and its unused `call_started` bookkeeping are removed
from both call directions. Peer hangup, native `ENDED`, shutdown and SIP's own
transaction/session handling retain their existing paths. No replacement call
duration limit is introduced. Audio/codec/PCM, registration and settings code
are unchanged.

The isolated ARM regression holds an outgoing IMS and incoming CS dialog for305
real seconds, checks ongoing synthetic duplex RTP/PCM and then normal hangup.
Each case runs in a separate disposable container. Normal `make test-sip` and
`make ci` include both cases; no test contacts the physical modem or SIM.
Local `make ci` passed the complete build, Go/JS/native/ARM fixtures, both
305-second calls, workflow regressions,28-file package/check and publication/
documentation audits. Each long call exchanged15250 RTP and15250 PCM frames
before normal hangup. A negative control ran the original checksum-matching
SIP binary through the same305-second fixture and correctly failed because
the dialog had ended before peer hangup. The final bounded-window/freshness and
duration-reporting fixture refinements also passed the short duplex cases.
The production binary was unchanged by those fixture-only refinements.

New SIP MD5 is `1d57fb3078687bbc74ec8e0808ac8606`, SHA256
`6a2059b9a3df881c9a2bc82940ed67f929ff2c4f0518d9cc69a2fe40d2ca321a`.
Installation uses the existing guarded native/SIP updater; its native candidate
must exactly match the already installed/running native MD5
`62a9352296662a098986228670a2486b`, so only SIP bytes may differ. A direct remote
ADB transfer of compressed SIP failed checksum validation before any service
shutdown or replacement. The retry serves each explicit public artifact through
a temporary HTTP endpoint on the Pi's USB interface and checks its device hash.
The guarded update completed at15:49:53 UTC. Native/SIP are3622/3623 with
ready IMS/voice, backend IMS and VOWIFI_SMS selected. The updater verified the
new running SIP hash, unchanged native bytes, boot, settings, ring guard,
private IMS/media and CS artifacts. No modem reboot, real call, SMS submission
or answer was initiated. The local checked backup is
`private/backups/native-update-20261031T154847Z`.

The source, regression tests and this deployment record are published together
to GitHub `main`. The normal Firmware workflow runs the same `make ci` there;
hosted results are separate from the completed local CI and modem checks.
Receipts retained under ignored `reports/` include:

- `call-duration-fix-ci-20261031.log`
- `sip-call-lifetime-outgoing.json` and `sip-call-lifetime-incoming.json`
- `call-duration-negative-control-20261031.json`
- `call-duration-final-fixture-20261031.log`
- `call-duration-update-install-usb-http-20261031.log`
- `native-update-install.json`
- `call-duration-final-check-20261031.json`
- `call-duration-fix-github.json`

The lifetime fixture is software evidence under ARM emulation. A new physical
conversation longer than five minutes has not been initiated by the agent.

## Initial read-only diagnosis

Read-only diagnosis on 2026-10-31 (Asia/Nicosia). Five retained outgoing calls
were cleared locally after 299–300 logged seconds from admission. The installed
SIP gateway contains an unconditional 300-second call-duration limit. Its running
executable and installed file both match the local SIP build, MD5
`bf43f7374bdc926c6fd7c23d6703e9b6`, SHA256
`a24e557e360bd25f402997007ba3a12ea4fce9ca2e849407364258824c01c67c`.
This diagnoses the observed five-minute series; no firmware correction was
installed during this investigation.

## Source and binary evidence

In [the SIP gateway](../firmware/mf79u/src/modem-sip-gateway.c), `incoming()`
sets `call_started=time(NULL)` when the SIP client starts an outgoing SIM call.
The `INCOMING` command also sets it for calls forwarded from the SIM. The main
loop unconditionally runs this check, including after a call is connected:

```c
if(call_started && time(NULL)-call_started>=300){
    released=1;
    pjsua_call_hangup(call,487,NULL,NULL);
    puts("HANGUP");
    call_started=0;
}
```

`SIP_CONNECTED` does not cancel or reset this timer. Ringing therefore consumes
part of the five-minute allowance. The native controller handles `HANGUP` by
clearing its owned cellular leg. Both call directions and the IMS/CS paths use
this shared SIP loop; only outgoing IMS calls are the physical evidence here.
The matching ARM binary contains the elapsed-time subtraction, `cmp r0,#300`
at address `0x10d98`, followed by the hangup call with status487. The limit is
present in the production build, outside diagnostic compile-time guards.

## Retained physical call evidence

The following are differences between monotonic, integer-second native events.
Calendar start times are approximate, reconstructed from process starttime,
device uptime and host UTC, then converted to Asia/Nicosia. Durations do not
depend on that calendar conversion. The SIP timer uses wall-clock seconds and
starts just before native admission, explaining a 299-second native delta.

| Approximate start, local time | Admission → local clear | Connected conversation |
| --- | --- | --- |
| 16:25:38 | 300 s | 277 s (4:37) |
| 16:30:52 | 300 s | 288 s (4:48) |
| 16:36:02 | 299 s | 291 s (4:51) |
| 16:41:10 | 300 s | 290 s (4:50) |
| 16:46:19 | 299 s | 291 s (4:51) |

Each of these five calls records local `SIP_RESULT code=487`, then native
`call_ended`, followed by IMS **TX BYE** and a200 response. No IMS RX BYE precedes
their local clear. No IMS deregistration, tunnel loss, backend switch or runtime
restart is retained during this series. Together with the exact binary limit,
this establishes local gateway clearing as the cause of these disconnects.
The later sixth outgoing call, around16:51:23, instead has IMS **RX BYE** before
local SIP teardown; its exact end timestamp is not retained, and it is excluded
from the five timer matches.

At inspection the modem was idle with native1566/SIP1612, `VOWIFI_SMS`,
`imsAccess=WIFI`, USB uplink, IMS/voice ready and CS signaling/audio disabled.
The SIP role was SERVER with no current registered client binding. These
current facts are separate from the historical call evidence. The local macOS
Linphone database contains no2026-10-31 call rows and was not used to infer the
reported calls' durations.

## Initial diagnosis scope and receipts

The diagnostic used the repository root Makefile and the existing remote ADB
adapter through `oc` on the Pi's k3s kubeconfig. A bounded temporary host-access
pod provided USB access; it is removed after inspection. No call, SMS, answer,
setting change, runtime replacement, radio action or modem reboot was issued.
Native/SIP PIDs remained unchanged during the reads. Raw logs, identities,
numbers, SIP payloads, user settings and secrets were not saved. Allowlisted
scalar evidence and the diagnostic helper remain under ignored `reports/`:

- `call-duration-diagnosis-20261031.json`
- `call-duration-diagnosis.py` and `call-duration-diagnosis.mk`
- `call-duration-binary-20261031.txt`

`make audit` passed syntax, migration coverage, publication secret scanning and
all49 Markdown documents/439 local links. Final `make device-status` retained
native1566/SIP1612, idle/ready IMS and the same mode/guard. Firmware builds,
package regeneration and physical call tests were unnecessary for this
documentation-only diagnosis and were not performed.

At diagnosis, the proposed correction was removal of the unconditional limit.
The authorized implementation and installation are recorded above. No new
physical call was authorized or initiated as part of this correction.
