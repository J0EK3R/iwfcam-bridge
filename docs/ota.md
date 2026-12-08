# OTA provisioning (firmware update over the LAN)

> **WARNING - unvalidated on real hardware, brick risk.**
> Everything in this document and in the `ota` subcommand has been exercised **only** against the `fakecam`
> simulator in this repository's test suite. It has **never** been run against a real camera. The facts about the
> camera's firmware below come from a static analysis of the firmware image (task 080); they are reconstructed
> from disassembly, not observed on hardware. Before ever pointing `ota` at a real camera:
> - There is **no signature check and no FNV/hash recomputation on the device** - the device accepts any package
>   whose RBL header and body CRC-32 fields are internally consistent, whatever its actual content is. A CRC-valid
>   but functionally broken image will boot into a dead app.
> - There is **no A/B partition**: a bad flash is only recoverable over the hardware **UART/SWD** path, not over
>   the network. Have a UART recovery procedure ready (and tested on a camera you are willing to lose) before any
>   real attempt.
> - Only ever serve an image you obtained **yourself**, from your **own** camera, as described below. Never serve
>   an image you cannot fully account for.
> - This step of the project (see `tasks/081-iwfcam-ota-provisioning/task.md`) is explicitly scoped to the
>   simulator; real-hardware testing is a separate, supervised follow-up, not covered by anything here.

## How it works

The real camera does **not** receive firmware bytes over the session that logs it in. Instead, the controller
hands it a download **URL** on the control channel; the camera then opens its *own* HTTP client, fetches that URL
and verifies the result itself before writing it to its OTA/app partition. This repository's `ota` subcommand
reproduces only the trigger and the HTTP serving side of that flow - see
[`internal/fakecam/ota.go`](../internal/fakecam/ota.go) for the simulated camera side used by the tests.

```
bridge (iwfcam-bridge ota)                      camera (real: unverified: / fakecam: verified)
  1. starts a tiny HTTP server for --file
  2. sends control 0x1a / 3 with the URL  ---->  3. acknowledges the trigger
                                                  4. GETs the URL with its own HTTP client
                                                  5. verifies the downloaded package (see below)
                                                  6. (real camera, reconstructed, unverified) writes
                                                     it to the OTA/app partition and reboots
```

The bridge never sees step 4-6: there is no documented protocol message that reports the download or verification
outcome back over the session, so `ota`'s exit code only reflects whether the **trigger** was acknowledged.

### The 0x1a / 3 trigger

Control class `0x1a` (the same class as the device-info read, sub 0) sub `3`: a fixed-size payload that carries the
download URL. Implemented in [`internal/protocol/ota.go`](../internal/protocol/ota.go).

```
payload (0xcc = 204 bytes total)
  offset 0x00     : 0x01 (start download; 0x00 would be a status poll)
  offset 0x01..03 : 0x00 (reserved)
  offset 0x04     : URL, NUL-terminated ASCII, at most 0x98 (152) bytes including the NUL
  offset 0x9c..cc : zero-filled
```

Only camera firmware builds that implement URL-based OTA act on this command; other builds merely acknowledge it
and never download anything.

The overall payload size (~0xcc bytes) and the URL field size (up to ~0x98 bytes) are documented from the static
analysis of the controller/camera. **The exact split between the URL field and the trailing bytes is this
implementation's own assumption**: the controller's real trigger, built from a `queryUpgrade` answer, would also
carry an `id`, `UPKType`, `UPKTypeString` and `CurrVer` in that trailing space so the *camera* could in principle
re-derive the same URL - but since we hand it a complete, ready-made URL directly, those fields are not needed and
are left zero. This has not been confirmed against a real camera; if it turns out the camera validates those
trailing bytes, the trigger would need to be revisited.

### Verification on the camera (reconstructed, unverified on hardware)

In this order, as reconstructed from the firmware disassembly:

1. **Pack-header type check.** An unrecognised pack type is rejected ("Unknown PackHead"). **Not modelled by
   fakecam**: the exact field layout of this check is not known from the analysis.
2. **Magic normalisation.** The RBL header's 4-byte magic is **not required** to already read `"RBL\0"` - if it
   doesn't, the device overwrites it with `"RBL\0"` before computing the header CRC. This is why genuine vendor
   packages actually carry a *different* 4 bytes (`20 20 80 0c`) in that slot: the device always normalises it
   back before checking.
3. **Header CRC-32**, a standard reflected CRC-32 (polynomial `0xedb88320`) over the 92 header bytes with the
   magic normalised to `"RBL\0"`, checked against the header's own `hdr_crc32` field.
4. **Full-length check**: the downloaded byte count must equal the header's `pkg_size` field.
5. **Size-fits-partition check**: `pkg_size` must fit the OTA/app partition ("UPD Too Big").
6. **Body CRC-32**: a CRC-32 of the downloaded body (the AES-encrypted bytes, *before* decryption) checked against
   the header's `body_crc32` field.

There is **no signature check** and **no on-device recomputation of the FNV-1a-32 `hash` field** - the device
never re-verifies the plaintext/raw image at download time. The AES decryption and gzip decompression happen on
the device's **next boot**, not during the download; the gzip stream's own CRC-32 trailer is what would catch a
corrupted *plaintext* at that later point, which is out of scope for everything this repository simulates.

`fakecam`'s [`verifyRBL`](../internal/fakecam/ota.go) ports checks 2-6 above (it has no OTA partition, so
step 5 uses a stand-in size limit). Step 1 (pack-header type) is **not implemented** because its exact field
layout was not pinned down by the static analysis; fakecam only rejects an image too short to hold the 96 byte
header, which is a parsing guard, not the pack-type check. Do not read a fakecam "accept" as proof that the
real device's pack-type check passes.

### RBL package format

```
96 byte header                                           body (gzip -> AES-256-CBC)
magic[4] | algo u16 | algo2 u16 | timestamp u32 | name[16] | version[24] | sn[24]
body_crc32 u32 | hash(FNV-1a-32) u32 | raw_size u32 | pkg_size u32 | hdr_crc32 u32
```

`raw -> gzip (zlib deflate) -> PKCS#7 pad to 16 bytes -> AES-256-CBC` with the packager's **public default** key
and IV (`0123456789ABCDEF0123456789ABCDEF` / `0123456789ABCDEF` - not a secret of any specific device, documented
in the firmware's own packaging tool).

## Building a "cloud raus" image from your own firmware

**Only ever do this with a firmware image you downloaded yourself, from your own camera** (e.g. from the vendor's
public update server). Do not use an image from an untrusted source: there is no
signature check on the device, so a malicious image is just as "valid" as a legitimate one.

1. Unpack the stock image to the raw app partition image with an RBL unpacker (AES-256-CBC decrypt with the
   public default key/IV, then gunzip; not part of this repo; shown as `fw_unpack_rbl.py`):
   ```sh
   python3 -I fw_unpack_rbl.py BK56-W2C-<version>.bin app-<version>.raw.bin
   ```
2. Apply the "cloud raus" patch: the camera's config-defaults loader writes four cloud/relay server strings
   (hostnames/IPs) into its live nvram store on first boot / factory reset. Overwriting those same-length,
   NUL-padded string slots in the raw image with `0.0.0.0` (same length, zero-padded) means the camera never has a
   cloud/relay address to dial. The byte offsets come from the
   firmware analysis notes (task 080, "low risk" patch catalogue); this repository does not script
   the patch itself (it only builds and serves the result).
3. Repack with an RBL packer, shown as `fw_pack_rbl.py` (not part of this repo; the same recipe `BuildTestRBL` in
   [`internal/fakecam/rblfixture.go`](../internal/fakecam/rblfixture.go) uses for its tiny test fixtures, but on
   your real raw image):
   ```sh
   python3 -I fw_pack_rbl.py app-<version>-cloudraus.raw.bin BK56-W2C-<version>-cloudraus.bin
   ```
4. **nvram-reset caveat**: the four server strings above are *defaults*, only written into the live config store on
   a factory reset or first boot. A camera that has already run any firmware keeps whatever values are already in
   its nvram, so flashing a "cloud raus" image alone does **not** retroactively clear a camera that is already
   phoning home - a factory reset (or an explicit nvram overwrite, not covered here) is additionally needed for the
   "cloud raus" effect to actually take hold.
5. Only then - and only against `fakecam` until real-hardware testing is explicitly planned and supervised - serve
   the result:
   ```sh
   iwfcam-bridge ota --ip <camera> --file BK56-W2C-<version>-cloudraus.bin
   ```

## Testing against fakecam

`internal/fakecam/ota_test.go` and `cmd/iwfcam-bridge/cmd_ota_test.go` drive the full loop in-process: the fixture
is built in memory by `fakecam.BuildTestRBL` (no firmware file of any kind is read from or written to this
repository), served by `internal/ota.Server` on loopback, triggered with `protocol.OTATrigger`, and
`fakecam.Cam.LastOTA()` reports whether the simulated camera accepted it. A flipped body byte (simulating download
corruption) is rejected by the body-CRC32 check; a URL longer than the documented field is rejected by
`OTATrigger` itself before anything is sent.
