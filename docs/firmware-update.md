# Installing and restoring stock firmware (`fw`)

> **WARNING - unvalidated on real hardware, brick risk.**
> Flashing goes through the same trigger and HTTP serving path as the `ota` subcommand, which has been exercised
> **only** against the `fakecam` simulator, never against a real camera. Read the warning at the top of
> [ota.md](ota.md) before flashing a real camera: there is no A/B partition, a bad flash is recoverable only over
> the hardware UART path, and the device accepts any package whose RBL CRC fields are internally consistent.
> The `fw` tests use a mock update server and the simulator only; no real camera or vendor server is contacted.

## What it does

`fw` shows which firmware is installed, which is the latest **official** one, and flashes either an official
image, an image of your own, or a saved stock image. There is one flash path (serve a verified local `.bin` over
HTTP, send the OTA trigger from [ota.md](ota.md)) and three ways to obtain the file:

| Source | Command | File |
| --- | --- | --- |
| Official (vendor) | `fw update --official` | downloaded into the cache directory |
| Your own image | `fw update --file PATH` | the path you give |
| Saved stock image | `fw restore` | the restore image in the cache directory |

Every image is verified with the camera's own download-time checks (RBL magic normalisation, header CRC32, length,
body CRC32 - the same code the simulator uses, `internal/rbl`; the partition-size check is NOT applied, since the real partition size is unknown and the camera checks it itself) **before** it is offered; an image that fails
is refused and nothing is sent.

## Commands

```
iwfcam-bridge fw check   --ip <camera>              # installed vs latest official (read-only)
iwfcam-bridge fw fetch   --ip <camera>              # download + verify + save, do not flash
iwfcam-bridge fw update  --ip <camera> --official   # download latest official, verify, flash
iwfcam-bridge fw update  --ip <camera> --file my.bin
iwfcam-bridge fw restore --ip <camera>              # flash the saved stock image again
```

- The installed version is read from the camera (device info, control class 0x1a, and the info service on UDP
  17900, which also reports the model string the update query is built from).
- Every flash prints a warning and asks you to type `yes`; `--yes` skips the question. Anything else aborts and
  sends nothing (exit code 1).
- `fw update --official` does nothing (exit 0) when the service has nothing newer than the installed version.
- After the trigger is acknowledged the bridge keeps serving for `--serve-for` (default 60 s). Like `ota`, it
  cannot observe whether the camera accepted and applied the image.

## Latest official only - no history

The update service answers a query with the **single latest** upgrade for the installed version it is told about.
It has **no endpoint that lists releases**, and this tool deliberately does not try to enumerate older versions.
You can therefore see and install "the latest official firmware", not pick an arbitrary older one.

Consequence for restoring: when the camera already runs the latest official version, the service has nothing newer
and `--official` reports "nothing to do". To obtain the stock image anyway, use
`fw fetch --query-version 1.5.0` (ask as if an older version were installed; any version lower than the latest
works) - it downloads and verifies the image and saves it as the restore image. Do this **before** flashing a
custom image, then `fw restore` brings the stock image back.

## Where images are stored

Never in the repository. The cache directory defaults to `<user cache dir>/iwfcam-bridge/firmware` (on Linux
`~/.cache/iwfcam-bridge/firmware`; override with `--cache-dir`):

```
<cache dir>/stock/<file name from the service>   downloaded official images
<cache dir>/restore-stock.bin                    the saved restore image (copy of the latest official download)
```

The downloaded firmware belongs to the vendor; it is fetched at runtime on your own host and is not redistributed.
The restore image is overwritten by each newer official download; copy it elsewhere if you want to keep a
particular version.

## How the update query is built

The query is `GET /upk/queryUpgrade?UPKType=<n>&UPKTypeString=<s>&CurrVer=<u32>&lng=en` and the download is
`GET /upk/download?id=<id>&UPKType=<n>&UPKTypeString=<s>&CurrVer=<u32>`, sent to the update server (port 808) with
User-Agent `iWFCam App`. The `Host` header is the dotted IP of the server, without port: a hostname there is
answered with a 403 filing block. The parameters come from the camera's model string (for example `1.5.12 A BH&C`)
and contain no camera identifier:

- `CurrVer`: the dotted version before the first space, packed `a<<24 | b<<16 | c<<8 | d`;
- the last word after the space, cut to 7 characters, is the model tag; a tag starting `B9` gives UPKType 101 /
  `ipc_bk30w_b9`, any other tag UPKType 99 / `bk30w_unk_<tag>` (the tag is cut at a `&`, which is what the service
  sees); a model string without a space gives UPKType 100 / `ipc_bk30w_comm`.

The answer is JSON with `statusCode` 200 (an offer: id, version code, file name, release note, release time) or 204
(no update). The service sends no hash; integrity relies on the CRC fields inside the image.
