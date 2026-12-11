# Command line

`iwfcam-bridge` has several modes in one binary:

| Mode | Call | Purpose |
| --- | --- | --- |
| stream (default) | `iwfcam-bridge --ip <camera> --output <rtsp-url \| ->` | Publish video and audio (go2rtc). Unchanged; `stream` may be written as an explicit first word. |
| `search` | `iwfcam-bridge search` | List the cameras on the LAN. |
| `info` | `iwfcam-bridge info --ip <camera>` | Read-only status report. |
| `set` | `iwfcam-bridge set --ip <camera> ...` | Change night vision, status LED, brightness, contrast, flip, mirror. |
| `ota` | `iwfcam-bridge ota --ip <camera> --file <path>` | Trigger a firmware OTA. **Simulation only, see [ota.md](ota.md) - verified against the fakecam simulator, unvalidated on real hardware.** |
| `fw` | `iwfcam-bridge fw check\|fetch\|update\|restore --ip <camera>` | Installed vs latest official firmware; install or restore stock firmware. **Simulation only, see [firmware-update.md](firmware-update.md).** |
| `sdcard` | `iwfcam-bridge sdcard status\|list\|format\|config --ip <camera>` | SD card status, recordings, guarded format, record settings. See [sdcard.md](sdcard.md). |
| `reboot` | `iwfcam-bridge reboot --ip <camera>` | Restarts the camera (control class 0x50, sent twice). It comes back with another session port, so search again before the next command. |
| `ir` | `iwfcam-bridge ir show\|set --ip <camera>` | Night-vision (IR LED) schedule. See [sdcard.md](sdcard.md). |

A first argument that is not a flag and not one of these words is an error (exit code 2). Results go to stdout,
logs to stderr. The stream options are described in [go2rtc.md](go2rtc.md).

## Common options

All modes take the same options with the same environment fallbacks:

| Option | Environment | Default | Meaning |
| --- | --- | --- | --- |
| `--ip` | `IWFCAM_IP` | | Camera IPv4 address **or host name** (for example `camera.example.lan`). A name is resolved at the start of every (re)connect, so address changes are followed. |
| `--uid` | `IWFCAM_UID` | | Select the camera by UID (broadcast search). |
| `--password`, `--password-file`, `--plain-password` | `IWFCAM_PASSWORD`, `IWFCAM_PASSWORD_FILE` | `8888`, then empty | Camera password, see the README. |
| `--search-timeout` | | `5s` | Time budget of the camera search before a login. |
| `--log-level` | `IWFCAM_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error`. |

`info` and `set` need `--ip` or `--uid`. They do not set the camera clock, and they log out when they finish, which frees
the session slot (the camera has 8 slots).

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Success. |
| 1 | Runtime error: camera not found, no answer, a command was not acknowledged. |
| 2 | Usage or configuration error, rejected password. Nothing was sent. |
| 3 | `set`, `sdcard config`, `sdcard format`, `ir set`: the camera acknowledged, but the read-back shows another value (format: the card did not report all space free). |

## search

```
iwfcam-bridge search [--ip HOST] [--timeout 3s] [--json] [--broadcast ADDR]
```

Sends the LAN search (UDP 10104) and the device info request (UDP 17900) and merges the answers per camera. Without
`--ip` the requests are broadcast; with `--ip` they go to that camera only. Exit code 1 when nothing answers.

```
UID          IP            PORT   MAC                FIRMWARE
EXAMPLE-UID  192.0.2.10    41000  02:00:5e:00:53:01  1.5.12 A BH&C
```

`--json` prints a list of `{"uid", "ip", "port", "mac", "firmware"}`; `mac` and `firmware` are `null` when the info
service did not answer. The info answer also contains other fields (server names and a credential-like value); they are
never read, shown or logged.

## info

```
iwfcam-bridge info --ip HOST [--json] [--timeout 4s]
```

```
uid:          EXAMPLE-UID
address:      192.0.2.10
mac:          02:00:5e:00:53:01
hardware:     1.2.0.0
firmware:     1.5.12.0
fw text:      1.5.12 A BH&C
battery:      87 % (4120 mV), charging: no
sleep mode:   off (idle 60 s)
wifi:         connected, signal 78 %
night vision: off
status led:   on
brightness:   50
contrast:     50
```

| Field | Source |
| --- | --- |
| mac, fw text | device info service (UDP 17900), not part of the session |
| hardware, firmware | device record (class 0x1a) |
| battery percent, voltage, charging | the camera's battery push (about every 2 s; charging is only in this record), else the power record |
| sleep mode, idle time | power record (0x22 / 0) |
| wifi connected, signal | Wi-Fi record (0xe / 2); numbers only, the network names are never read |
| night vision, status led | settings record (0x13 / 1) |
| brightness, contrast | stream parameter record (class 0), read with media mask 0 |

Fields the camera did not answer within `--timeout` show `unknown` (JSON `null`); the exit code is 0 when at least one
status answer arrived, else 1. Flip and mirror are not readable and not shown. `--json` prints one object:

```json
{"uid":"EXAMPLE-UID","address":"192.0.2.10","mac":"02:00:5e:00:53:01","hardware":"1.2.0.0","firmware":"1.5.12.0",
 "firmware_string":"1.5.12 A BH&C","battery":{"percent":87,"millivolt":4120,"charging":false},
 "sleep_mode":{"enabled":false,"idle_seconds":60},"wifi":{"connected":true,"signal_percent":78},
 "night_vision":false,"status_led":true,"brightness":50,"contrast":50}
```

`info` can run while another process streams from the same camera; the stream keeps running.

## set

```
iwfcam-bridge set --ip HOST [--night-vision on|off] [--led on|off] [--brightness 0..100] [--contrast 0..100]
                  [--toggle-flip] [--toggle-mirror] [--timeout 3s] [--no-verify] [--json]
```

At least one setting is required; values are checked before anything is sent. Settings are applied in this fixed order:
night vision, led, brightness, contrast, flip, mirror.

- `--toggle-flip` and `--toggle-mirror` **toggle** the vertical flip and the horizontal mirror. The camera does not report
  their state, so there is no "set to" form: running the option twice restores the picture. Whether the picture is
  currently flipped has to be judged from the picture.
- Each command is sent once and must be acknowledged by the camera within `--timeout`. Night vision, led, brightness
  and contrast are idempotent: when no acknowledgement arrives within 1 s they are sent a second time. Toggles are never
  resent. A command that is not acknowledged ends `set` at once with exit code 1 ("state unknown"); later settings
  are not sent.
- Unless `--no-verify` is given the new state is read back (night vision and led from the settings record, brightness and
  contrast from the stream parameters). A different value gives exit code 3.
- Resolution is not offered: the camera ignores it.

```
night vision: on (confirmed)
brightness: 70 (confirmed)
flip: toggled (acknowledged, state not readable)
```

`--json`: `{"results":[{"setting":"night_vision","requested":true,"acked":true,"confirmed":true,"observed":true}]}`
(`confirmed` is `null` for toggles and with `--no-verify`).

## ota

```
iwfcam-bridge ota --ip HOST --file PATH [--bind HOST:PORT] [--serve-for 60s] [--timeout 3s] [--json]
```

**Read [ota.md](ota.md) before using this.** It starts a small local HTTP server for the firmware file at `--file`
and sends the camera the OTA trigger (class 0x1a / sub 3) with that server's URL. The camera is expected to fetch
and verify the file itself; `ota` only reports whether the trigger was **acknowledged**, not whether the download
or the verification on the camera succeeded (the real protocol does not report that back over the session).

- `--file` is required and must point at a readable, non-empty file; it is never copied or embedded anywhere, only
  served from that path while the command runs.
- `--bind` overrides the automatically detected LAN address and port (default: the bridge's own LAN interface
  towards the camera, auto-detected, ephemeral port).
- `--serve-for` (default 60 s) is how long the HTTP server keeps running after the trigger is acknowledged, so the
  camera has time to perform its GET asynchronously.
- Exit code 0 only means "acknowledged"; 1 is a runtime error (not acknowledged, or the HTTP server failed); 2 is a
  usage or login error (nothing was sent).

```
firmware url: http://192.0.2.5:54321/firmware.bin
trigger acked: true
```

## sdcard and ir

All actions take the common options and `--json` (one JSON object) and `--timeout`. Details and protocol facts: [sdcard.md](sdcard.md).

| Call | What it does |
| --- | --- |
| `sdcard status` | Card present, total / free / used in **MiB**, recording state, record mode (`off`, `event`, `schedule`), resolution, clip length in minutes, record audio, loop. |
| `sdcard list` | Recordings: name, start, end (camera local time, no time zone), duration, size in bytes. Default timeout 8 s. |
| `sdcard format --confirm-erase [--yes]` | **ERASES the card.** Without `--confirm-erase` nothing is sent (exit 2). Asks to type `ERASE` unless `--yes`. Refuses without a card. Exit 3 if the card does not report all space free within `--timeout` (15 s). |
| `sdcard config [--rec-mode off\|event\|schedule] [--record-audio on\|off] [--loop on\|off] [--clip-minutes 1..30] [--rec-start HH:MM --rec-end HH:MM] [--no-verify]` | Change record settings (at least one flag). `--rec-start/--rec-end` set the record schedule window, the same on all 7 days (15 minute grid, `00:00`-`00:00` = the whole day = continuous recording); `status` shows it as `rec window`. The mode `schedule` records only inside this window. Read-modify-write with read-back. **Derived from static analysis, not verified on hardware.** |
| `sdcard download <name> [--out FILE] [--force]` | Saves a recording (chunked download, size and AVI header checked, atomic rename), see [sdcard.md](sdcard.md). |
| `sdcard play <name> --output <rtsp-url \| -> [--seek N] [--speed N]` | Streams a recording as Motion-JPEG to go2rtc (RTSP) or stdout, see [sdcard.md](sdcard.md). |
| `sdcard thumb <name> [--dump-raw FILE]` / `sdcard play <name> --dump-raw FILE` | Read-only raw capture of the thumbnail and playback replies, see [sdcard.md](sdcard.md). |
| `ir show` | The schedule: `19:15-05:15` or `off`, mode, the three slot words. |
| `ir enable` / `ir disable` | Switch the schedule on (mode 2) or off (mode 0); the window (mask) the camera holds stays. Read-modify-write with read-back. **Derived from static analysis, not verified on hardware.** |
| `ir set (--on HH:MM --off HH:MM \| --disable) [--no-verify]` | Set the daily IR LED window (15 minute grid; `--off` earlier than `--on` means the next morning) or clear it (`--disable`: mode 0 and an empty mask). Read-modify-write with read-back. **Derived from static analysis, not verified on hardware.** |

## Safety

- The commands of `sdcard` and `ir` are the only way to send 0x0f/1, 0x0f/4 and 0x13/2; the format additionally needs
  an explicit confirmation (see [sdcard.md](sdcard.md)).
- Only the commands in the allow-list of `set` can be built: night vision (0x13 / 3, 4), status LED (0x13 / 5), flip and
  mirror (0x8 / 1, 2), brightness (0x6 / value), contrast (0x7 / value). Everything else, in particular the sleep
  command (0x22 / 5), is refused before a packet is built; a test enumerates all class and sub combinations.
- `info` only sends the allow-listed reads. There are no Wi-Fi or password writes.
- Network names (SSIDs) in the Wi-Fi record are never read, printed or logged, and the station address is not shown.

## Examples

```sh
iwfcam-bridge search
iwfcam-bridge info --ip camera.example.lan
iwfcam-bridge set --ip 192.0.2.10 --led off --brightness 60
IWFCAM_IP=camera.example.lan iwfcam-bridge set --night-vision on --json
```

## fw

See [firmware-update.md](firmware-update.md) (read the warning there and in [ota.md](ota.md) first).

```
iwfcam-bridge fw check   --ip HOST [--json]
iwfcam-bridge fw fetch   --ip HOST [--cache-dir DIR]
iwfcam-bridge fw update  --ip HOST (--official | --file PATH) [--yes] [--bind HOST:PORT] [--serve-for 60s]
iwfcam-bridge fw restore --ip HOST [--yes] [--bind HOST:PORT] [--serve-for 60s]
```

Common `fw` options: `--cache-dir` (default `<user cache dir>/iwfcam-bridge/firmware`), `--vendor-url` (update
service base URL, for mirrors and tests), `--query-version a.b.c` (ask the service as if that version were
installed), `--timeout`, `--json`. Exit codes: 0 success or nothing to do, 1 runtime error or flash refused at the
prompt, 2 usage or login error or an image that failed verification (nothing sent).
