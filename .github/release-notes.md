iwfcam-bridge @TAG@

LAN bridge that makes an iWFCam camera (UDP "TEG" protocol, no cloud) available as a go2rtc source via `exec:`.

Tested: gofmt clean, go vet, unit/integration tests with the race detector passed in CI for this tag. Run on real hardware: linux/amd64 (go2rtc in a Proxmox VM) and windows/amd64 (standalone, no go2rtc); arm64, armv7 and android are compile-checked only.

| File | Platform |
| --- | --- |
| `iwfcam-bridge-linux-amd64` | x86-64 VM / PC, HA OS on x86-64 |
| `iwfcam-bridge-linux-arm64` | Raspberry Pi, HA OS on arm64 (untested) |
| `iwfcam-bridge-linux-arm` | Raspberry Pi 32-bit OS (armv7 and newer; not Pi Zero / Pi 1; compile-checked only, not run yet) |
| `iwfcam-bridge-windows-amd64.exe` | Windows 10/11 x64 (tested standalone; go2rtc on Windows not yet tested) |
| `iwfcam-bridge-android-arm64` | Termux / Android box (command line, not an app; compile-checked only, not run yet) |
| `SHA256SUMS` | Checksums |

Quick install:

```sh
curl -fL -o /usr/local/bin/iwfcam-bridge https://github.com/@REPO@/releases/download/@TAG@/iwfcam-bridge-linux-amd64
chmod +x /usr/local/bin/iwfcam-bridge
iwfcam-bridge --version
# go2rtc stream:
# exec:/usr/local/bin/iwfcam-bridge --ip 192.168.1.50 --output {output}#killsignal=15#killtimeout=5
```

Windows and Android: notes are in the document linked below.

Details: https://github.com/@REPO@/blob/@TAG@/docs/go2rtc.md
