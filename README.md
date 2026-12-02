# iwfcam-bridge

LAN bridge that makes an iWFCam camera (UDP "TEG" protocol, no cloud) available as a [go2rtc](https://github.com/AlexxIT/go2rtc) source.
The camera can stay blocked from the internet.

## Features

- Talks to the camera on the local network only: search, login, live stream.
- MJPEG video and IMA-ADPCM audio (converted to PCMU), published to go2rtc over RTSP; raw MJPEG on stdout as an option.
- Finds the camera again after it restarts (its UDP port changes), reconnects automatically.
- Single static binary for linux/amd64, linux/arm64, linux/arm (armv7), windows/amd64 and android/arm64, no ffmpeg needed.
- H.264 cameras are not supported yet.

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

Set the camera password with the environment variable `IWFCAM_PASSWORD` (or `--password-file`) and
disable the camera's sleep mode in its app.
Setup for the Home Assistant add-on, a plain install (for example a Proxmox VM) and Docker is described in
[docs/go2rtc.md](docs/go2rtc.md); the wire protocol in [docs/protocol.md](docs/protocol.md).

## Releases

How to cut a release: [docs/release.md](docs/release.md).

## License

MIT, see [LICENSE](LICENSE) and [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
