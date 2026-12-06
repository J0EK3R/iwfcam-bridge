# Using iwfcam-bridge with go2rtc

go2rtc starts the bridge through an `exec:` source. The bridge publishes video (MJPEG) and audio (PCMU) to
go2rtc's built-in RTSP server; go2rtc then offers the stream as RTSP, WebRTC, MJPEG, HLS, ...

The configuration below was tested with go2rtc 1.9.14 (Proxmox VM, exec source and restart with killsignal) and 1.10.0 (both linux/amd64) and an
MJPEG camera.

## Watching the stream in a browser

The camera delivers MJPEG. go2rtc's default web player (WebRTC / MSE) cannot play MJPEG: the picture stays black
while the audio may play. Use one of the MJPEG-capable views instead (replace `cam1` and the host):

- `http://127.0.0.1:1984/stream.html?src=cam1&mode=mjpeg` (player page in MJPEG mode)
- `http://127.0.0.1:1984/api/stream.mjpeg?src=cam1` (plain MJPEG stream, also works in VLC)
- `http://127.0.0.1:1984/api/frame.jpeg?src=cam1` (single picture)

Home Assistant, Frigate and the normal go2rtc player need H.264. Add a transcoded second stream next to the
original one (recommended, tested: H.264 High + Opus 48 kHz via WebRTC in Firefox; needs `ffmpeg` on the go2rtc host, the Home Assistant
app ships it):

```yaml
streams:
  cam1: exec:/usr/local/bin/iwfcam-bridge --ip 192.168.1.50 --output {output}#killsignal=15#killtimeout=5
  cam1_h264: ffmpeg:cam1#video=h264#audio=opus
```

Use `cam1_h264` in browsers, Home Assistant and Frigate. The transcoding costs CPU on the go2rtc host. Browsers start the player muted (autoplay policy): click the
speaker icon to hear the audio.

### Watch with VLC

VLC plays go2rtc's RTSP output with video and audio (MJPEG + PCMU). Use Media -> Open Network Stream with
`rtsp://192.168.1.10:8554/cam1`, or:

```sh
vlc --rtsp-tcp --network-caching=300 rtsp://192.168.1.10:8554/cam1
```

`cam1_h264` works the same way.

## How the exec source works

- `{output}` in the command line is replaced by go2rtc with `rtsp://127.0.0.1:<rtsp port>/<generated path>`.
  The bridge connects to that URL and publishes a JPEG video track and a PCMU audio track. go2rtc's RTSP
  module must be enabled (it is by default).
- go2rtc starts the process when the first consumer connects and stops it when the last one leaves. Starting
  takes well under a second; the first picture follows as soon as the camera answers (normally 0.2 s).
- go2rtc stops the process with SIGKILL unless told otherwise. A killed bridge cannot switch the camera stream
  off and leaves a session slot occupied until the camera times it out (the camera has 8 slots). Always add
  `#killsignal=15#killtimeout=5` to the source: the bridge then stops the stream and exits within a moment.
- The password is only needed if the camera does not use `8888` or an empty password (see "Camera password" in the
  README). Where go2rtc passes the environment on, the bridge reads `IWFCAM_PASSWORD`. If go2rtc cannot get
  environment variables (Home Assistant add-on), use `--password-file`. Avoid `--password` on the command line:
  it is visible in the process list and in go2rtc's source list.
- If `exec: allow_paths:` is set in the go2rtc config, add the path of the bridge to it.

Minimal stream definition:

```yaml
streams:
  cam1: exec:/usr/local/bin/iwfcam-bridge --ip 192.168.1.50 --output {output}#killsignal=15#killtimeout=5
```

## Requirements for the camera

- The camera and the machine running the bridge must be in the same IP network (same subnet or VLAN, no NAT in
  between): the login tells the camera the address and UDP port to which it sends the media.
- Disable the sleep mode of the camera in its app. A sleeping camera does not answer and cannot be woken
  over the LAN.
- Block the camera's access to the internet at the router if you want it LAN-only; this does not affect the bridge.
- Use a camera password of at most 15 characters. Prefer one that is not the factory default (`8888`).

## Home Assistant go2rtc app (formerly add-on)

Tested: HA OS 18.4, HA Core 2026.12.0, go2rtc app 1.10.0, x86_64 (image and audio via the transcoded stream in the
go2rtc web UI). aarch64 is untested.

Newer Home Assistant versions call add-ons "apps" (Settings -> Apps, App store). The go2rtc app runs on the host
network, so UDP packets reach the camera directly. It reads `/config/go2rtc.yaml`, which is the Home Assistant
configuration folder (the folder with `configuration.yaml`), not an `addon_configs` folder. The bridge is a
static binary and needs no additional packages; put it at `/config/iwfcam-bridge`, where both the terminal app
and the go2rtc app see it. No `noexec` problem was observed.

1. Install the "Terminal & SSH" (or "Advanced SSH & Web Terminal") app and open its terminal.
2. Download and check the binary (`uname -m` shows `x86_64` for the amd64 file; for `aarch64` use
   `iwfcam-bridge-linux-arm64`, for `armv7l` `iwfcam-bridge-linux-arm`; both untested):

   ```sh
   cd /config && curl -fsSL -o iwfcam-bridge https://github.com/J0EK3R/iwfcam-bridge/releases/latest/download/iwfcam-bridge-linux-amd64 && chmod +x iwfcam-bridge && ./iwfcam-bridge --version
   ```

   To verify the checksum, download `SHA256SUMS` from the same release and compare it with `sha256sum iwfcam-bridge`.
3. Optional quick test without go2rtc (writes 10 s of raw MJPEG):
   `timeout 10 /config/iwfcam-bridge --ip 192.168.1.50 --output - > /tmp/cam.mjpeg`
4. Only if your camera does not use `8888` or an empty password: create `/config/iwfcam.pass` with the camera
   password in the first line and add `--password-file /config/iwfcam.pass` to the command below.
5. Add the streams to `/config/go2rtc.yaml` (the second one is the H.264 stream for browsers, see above):

   ```yaml
   streams:
     cam1: exec:/config/iwfcam-bridge --ip 192.168.1.50 --output {output}#killsignal=15#killtimeout=5
     cam1_h264: ffmpeg:cam1#video=h264#audio=opus
   ```

6. Restart the app (Settings -> Apps -> go2rtc -> Restart) and open `cam1_h264` in the go2rtc web UI.

If the process does not start, check the app log: "permission denied" points to a `noexec` mount, "exec format
error" to the wrong architecture.

## go2rtc as plain install (for example in a Proxmox VM)

Tested (Proxmox VM, x86_64, go2rtc 1.9.14 as systemd service): the exec source with
`#killsignal=15#killtimeout=5` works (`systemctl restart go2rtc` stops the bridge cleanly and the stream is back right
after the restart), and the bridge reconnects after a camera power cycle. go2rtc's stream view shows the bridge
(127.0.0.1) publishing RTSP with MJPEG and PCMU (`pcm_mulaw`) tracks. The Proxmox web
console pastes only single lines: use SSH, or the one-line forms of the commands below.

1. Copy the binary and make it executable:
   `install -m 0755 iwfcam-bridge-linux-amd64 /usr/local/bin/iwfcam-bridge`.
   One line to download and install: `curl -fL -o /usr/local/bin/iwfcam-bridge https://github.com/J0EK3R/iwfcam-bridge/releases/latest/download/iwfcam-bridge-linux-amd64 && chmod +x /usr/local/bin/iwfcam-bridge`.
2. Only if your camera does not use `8888` or an empty password: give go2rtc the password in its environment. With systemd, put it into an environment file readable by
   root only:

   ```
   # /etc/go2rtc.env   (chmod 600)
   IWFCAM_PASSWORD=your-password
   ```

   ```ini
   # /etc/systemd/system/go2rtc.service (excerpt)
   [Service]
   EnvironmentFile=/etc/go2rtc.env
   ExecStart=/usr/local/bin/go2rtc -config /etc/go2rtc.yaml
   ```

3. go2rtc reads `go2rtc.yaml` from its working directory when it is started without `-config`; with the
   `WorkingDirectory=/opt/go2rtc` of the service that is `/opt/go2rtc/go2rtc.yaml` (otherwise use the path of
   `-config`, for example `/etc/go2rtc.yaml`):

   ```yaml
   streams:
     cam1: exec:/usr/local/bin/iwfcam-bridge --ip 192.168.1.50 --output {output}#killsignal=15#killtimeout=5
   ```

4. The VM needs a network interface in the camera's network. With Proxmox use a bridged interface (`vmbr0`)
   on the same LAN as the camera; a NATed network does not work (see requirements above).

Check the result:

```sh
curl -s -o frame.jpg -w '%{http_code} %{size_download}\n' 'http://127.0.0.1:1984/api/frame.jpeg?src=cam1'
curl -s http://127.0.0.1:1984/api/streams     # producer lists "video, JPEG" and "audio, PCMU/8000"
```

## Windows

1. Put `iwfcam-bridge-windows-amd64.exe` next to go2rtc, for example as `C:\go2rtc\iwfcam-bridge.exe`. The binary is
   unsigned: Microsoft Defender SmartScreen may warn on the first start ("More info" -> "Run anyway").
2. Only if your camera does not use `8888` or an empty password: either set `IWFCAM_PASSWORD` as a user environment variable before starting go2rtc, or
   write it into the first line of `C:\go2rtc\iwfcam.pass` and use `--password-file`.
3. Stream definition (forward slashes avoid quoting problems; no `#killsignal`):

   ```yaml
   streams:
     cam1: exec:C:/go2rtc/iwfcam-bridge.exe --ip 192.168.1.50 --password-file C:/go2rtc/iwfcam.pass --output {output}
   ```

Not yet tested: go2rtc on Windows. Tested without go2rtc, see "Standalone on Windows" below.

Windows has no SIGTERM: Go's `os.Process.Signal` only supports `Kill` there, so a graceful stop cannot be
requested by another process. go2rtc is therefore expected to end the bridge hard, so that it cannot log out of
the camera cleanly, and the camera is expected to keep the session slot until it times it out itself (see "no
free session slot" below). This behaviour is expected, not verified. Pressing Ctrl+C
when running the bridge in a console still stops it cleanly. Windows Firewall may ask once whether the program may
use the network: allow it for private networks (UDP to the camera).

### Standalone on Windows (tested)

Run in a console (Windows 11): login, MJPEG, Ctrl+C stops cleanly, and after a camera power cycle the bridge
reconnects ("camera went silent" after 10 s, then a new search and login). Write the raw MJPEG to a file:

```
cmd /c "iwfcam-bridge.exe --ip 192.168.1.50 --output - > cam.mjpeg"
```

Do not use `>` in PowerShell itself: it re-encodes the output as text and corrupts the binary data (hence `cmd /c`).
View the file with `ffplay -f mjpeg cam.mjpeg` or VLC with `--demux=mjpeg`.

## Android (Termux)

The android/arm64 binary is a command-line program, not an app. It was only compile-checked (it is a position
independent executable as Android requires); it was not run on a device.

1. In Termux download it into `$HOME` (Android refuses to run files from `/sdcard`, which is mounted `noexec`):
   `chmod +x iwfcam-bridge-android-arm64 && ./iwfcam-bridge-android-arm64 --version`.
2. For go2rtc on the same device point `exec:` at the full path; `#killsignal=15#killtimeout=5` works as on Linux.
3. Always pass `--ip`: Wi-Fi power saving on phones and boxes often filters broadcasts, so the broadcast search
   may find nothing.

## Docker (short)

Run go2rtc with host networking, mount the binary (and, if your camera does not use `8888` or an empty password, pass the password):

```yaml
services:
  go2rtc:
    image: alexxit/go2rtc
    network_mode: host
    environment:
      - IWFCAM_PASSWORD=your-password
    volumes:
      - ./go2rtc.yaml:/config/go2rtc.yaml
      - ./iwfcam-bridge:/usr/local/bin/iwfcam-bridge:ro
```

With `--ip` set, the bridge also works on a Docker bridge network, because the camera answers to the sender
address of the packet. Searching by broadcast (no `--ip`) needs host networking.

## Command line

```
iwfcam-bridge --ip <camera> --output <rtsp-url | ->  [options]
```

| Option | Environment | Default | Meaning |
|---|---|---|---|
| `--ip` | `IWFCAM_IP` | | Camera IPv4 address or host name (resolved at every connect). Without it the bridge searches by broadcast and needs `--uid`. |
| `--uid` | `IWFCAM_UID` | | Camera UID (broadcast search filter). |
| `--password` | `IWFCAM_PASSWORD` | none: `8888`, then empty | Camera password. Visible in `ps`; prefer the environment. An explicitly empty value is a configured (empty) password. |
| `--password-file` | `IWFCAM_PASSWORD_FILE` | | Read the password from the first line of a file. |
| `--plain-password` | | off | Send the password as plain text only (default: hashed, plain as fallback). |
| `--output` | | required | `rtsp://...` (go2rtc: `{output}`) or `-` for raw MJPEG on stdout (video only). |
| `--audio` | `IWFCAM_AUDIO` | `true` | `--audio=false` publishes video only. |
| `--search-timeout` | | `5s` | Time budget of one search. |
| `--heartbeat` | | `2s` | Heartbeat interval. |
| `--silence-timeout` | | `10s` | Reconnect when the camera sends nothing for this long. |
| `--nak` | | off | Experimental: request lost video fragments again (no measurable effect on the tested cameras). |
| `--no-time-sync` | | off | Do not set the camera clock on login. |
| `--log-level` | `IWFCAM_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error`. Logs go to stderr. |
| `--version` | | | Print the version. |

Password candidates: if no password is configured at all (no `--password`, no password file, `IWFCAM_PASSWORD`
not set), the bridge first tries the factory default `8888` and, when the camera answers "wrong password", the
empty password. It logs a warning when `8888` worked and an info when the empty password worked, and then uses only
that candidate for reconnects. Any configured password, including an explicitly empty one (`IWFCAM_PASSWORD=`),
is the only candidate. Attempt order: `8888` hashed, `8888` plain, empty hashed, empty plain (at most 4 login
attempts per round, 2 with a configured password); the bridge gives up after 3 rounds in which every attempt was rejected.

The subcommands `search`, `info` and `set` and the shared options are described in [cli.md](cli.md).

Precedence: command line, then environment, then default (`--password` beats `--password-file` beats
`IWFCAM_PASSWORD`). Exit codes: 0 clean stop, 1 runtime error, 2 configuration or login error.

Without `{output}` go2rtc reads the process's stdout instead. `--output -` writes concatenated JPEG images
(no audio) for that mode: `exec:/usr/local/bin/iwfcam-bridge --ip 192.168.1.50 --output -#killsignal=15`.

## Behaviour and troubleshooting

- **Camera restarts or Wi-Fi drops:** the bridge searches again (the session port changes on every camera
  restart), logs in and carries on with a growing pause between attempts (1 s ... 30 s). The picture stalls
  meanwhile; allow up to about 15 s after the camera is back.
- **Wrong password:** the camera answers with "wrong password". After three rounds of rejected logins (all candidates tried) the bridge exits
  with code 2 and does not try again. go2rtc starts it again on the next request, so fix the password
  promptly to avoid repeated attempts.
- **No picture, log says "camera not found":** wrong `--ip`, camera asleep (disable sleep mode), or the camera
  is in another network.
- **"no free session slot":** eight clients are connected, or earlier clients were killed without switching the
  stream off. Wait about half a minute.
- **H.264 cameras:** not supported. The bridge exits with "unsupported video codec" when the camera sends H.264.
- **Audio:** ADPCM audio is converted to PCMU. `--audio=false` removes the audio track.
- The log shows one statistics line every 30 s (frames, frames per second, dropped frames, bytes).
