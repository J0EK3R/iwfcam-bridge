iwfcam-bridge @TAG@

LAN bridge that makes an iWFCam camera (UDP "TEG" protocol, no cloud) available as a go2rtc source via `exec:`.

Tested: gofmt clean, go vet, unit/integration tests with the race detector passed in CI for this tag.

| File | Platform |
| --- | --- |
| `iwfcam-bridge-linux-amd64` | x86-64 VM / PC |
| `iwfcam-bridge-linux-arm64` | Raspberry Pi, HA OS on arm64 |
| `SHA256SUMS` | Checksums |

Quick install:

```sh
curl -fL -o /usr/local/bin/iwfcam-bridge https://github.com/@REPO@/releases/download/@TAG@/iwfcam-bridge-linux-amd64
chmod +x /usr/local/bin/iwfcam-bridge
iwfcam-bridge --version
# go2rtc stream:
# exec:/usr/local/bin/iwfcam-bridge --ip 192.168.1.50 --output {output}#killsignal=15#killtimeout=5
```

Details: https://github.com/@REPO@/blob/@TAG@/docs/go2rtc.md
