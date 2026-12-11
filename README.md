# iwfcam-bridge

LAN bridge that makes an iWFCam camera (UDP "TEG" protocol, no cloud) available as a [go2rtc](https://github.com/AlexxIT/go2rtc) source.
The camera can stay blocked from the internet.

## Features

- Talks to the camera on the local network only: search, login, live stream.
- MJPEG video and IMA-ADPCM audio (converted to PCMU), published to go2rtc over RTSP; raw MJPEG on stdout as an option.
- `--ip` accepts an address or a host name.
- Command line tools `search`, `info` and `set`: find cameras, read the status, change night vision, status LED, brightness, contrast, flip and mirror (see [docs/cli.md](docs/cli.md)).
- `ota`: trigger a firmware OTA. **Prototype, verified against a simulator only - read [docs/ota.md](docs/ota.md) before using it against real hardware.**
- `fw`: show the installed vs the latest official firmware and install or restore stock firmware. **Simulator-verified only, see [docs/firmware-update.md](docs/firmware-update.md).**
- `sdcard` and `ir`: SD card status, recordings list, guarded format, record settings and the night-vision schedule. **The two write commands are derived from static analysis, not verified on hardware - see [docs/sdcard.md](docs/sdcard.md).**
- `sdcard play <name> --output ...`: stream a recording from the SD card like the live stream (see [docs/sdcard.md](docs/sdcard.md)).
- `reboot`: restart the camera (`iwfcam-bridge reboot --ip ...`, see [docs/cli.md](docs/cli.md)).
- Finds the camera again after it restarts (its UDP port changes), reconnects automatically.
- Single static binary for linux/amd64, linux/arm64, linux/arm (armv7), windows/amd64 and android/arm64, no ffmpeg needed.
- H.264 cameras are not supported yet.

## Command line

Stream options and the `search` / `info` / `set` / `sdcard` / `ir` commands: [docs/cli.md](docs/cli.md).

## Build

```sh
make test     # vet + unit tests with the race detector
make cross    # static binaries for all five targets in dist/
```

Requires Go 1.26 or newer.

## Use with go2rtc

```yaml
streams:
  cam1: exec:/usr/local/bin/iwfcam-bridge --ip 192.168.1.50 --output {output}#killsignal=15#killtimeout=5
```

Disable the camera's sleep mode in its app. The camera password is described below. The default go2rtc web player cannot show MJPEG (black image): see "Watching the stream in a browser" in [docs/go2rtc.md](docs/go2rtc.md).

## Camera password

The password is taken from the first source that is set:

1. `--password` (visible in the process list and in go2rtc's source list, so avoid it),
2. `--password-file` or `IWFCAM_PASSWORD_FILE` (first line of the file),
3. `IWFCAM_PASSWORD`.

Prefer the environment variable or the password file. What the bridge tries:

| Configuration | Passwords tried (in this order) |
| --- | --- |
| None of the three sources is set | `8888` hashed, `8888` plain, empty hashed, empty plain |
| Explicitly empty (`IWFCAM_PASSWORD=`, `--password ""`, or an empty password file) | empty password only (hashed, then plain) |
| A password | that password only (hashed, then plain) |

- With `--plain-password` only the plain forms are sent.
- Without a configured password the bridge logs which candidate the camera accepted: a warning for the factory
  default `8888` (set a real password in the camera app), an info for the empty password. Reconnects then use only
  the accepted one.
- A password file that is named but cannot be read stops the bridge with exit code 2.
- If the camera rejects the password, the bridge gives up after 3 failed rounds (every attempt above rejected) and
  exits with code 2. go2rtc starts it again on the next request, so fix the password promptly: repeated wrong
  logins could trigger a lock-out on some cameras (not observed so far).
- The password can be at most 15 bytes (longer ones exit with code 2) and is never written to the logs.

Setup for the Home Assistant go2rtc app, a plain install (for example a Proxmox VM) and Docker is described in
[docs/go2rtc.md](docs/go2rtc.md); the wire protocol in [docs/protocol.md](docs/protocol.md).

## Releases

How to cut a release: [docs/release.md](docs/release.md).

## License

MIT, see [LICENSE](LICENSE) and [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
