# SD card and night-vision schedule

The `sdcard` and `ir` commands read and change the SD-card state and the weekly night-vision (IR LED)
schedule of a camera over the LAN session. Details of every flag are in [cli.md](cli.md).

## What is verified and what is not

| Operation | Command | Status |
| --- | --- | --- |
| Card status and record settings | `sdcard status` | Observed on real cameras (with and without card). |
| List recordings | `sdcard list` | Observed on a real camera (6 recordings). |
| Format the card | `sdcard format` | Observed on a real camera (free space equals capacity after about 2 s). **Destructive.** |
| Night-vision schedule, read | `ir show` | Observed on real cameras. |
| Change record settings | `sdcard config` | **Derived from static analysis, not verified on hardware.** |
| Change the night-vision schedule | `ir set` | **Derived from static analysis, not verified on hardware.** |

The two unverified writes always do a read-modify-write: the current record is read from the camera, only the
addressed fields are replaced, every other byte is sent back unchanged, and the result is read back and compared.
A mismatch is reported (exit code 3) instead of being hidden. Playback, download, thumbnails and deleting recordings
are not implemented and cannot be built.

## Protocol facts

All SD functions use control class `0x0f`; the sub command selects the operation.

| Sub | Direction | Meaning |
| --- | --- | --- |
| 0 | read | Status + record settings, one 120 byte record. The camera answers with a type 1 record carrying the 120 bytes **and** an empty type 2 acknowledgement; the data is the record with a payload. |
| 1 | write | The same 120 bytes with changed settings. |
| 2 | read | Recordings list. |
| 4 | write | Format. Empty payload; sent twice, 100 ms apart. |

### 120 byte record (little endian)

| Offset | Size | Field |
| --- | --- | --- |
| 0x00 | u32 | format tag |
| 0x04 | u32 | recording status: 0 idle, 1 recording |
| 0x08 | u32 | record mode (setting): 0 off, 1 event, 2 schedule |
| 0x0c | u16 x2 | width, height (not changed by the bridge) |
| 0x10 | u32 | clip length in **minutes** (setting) |
| 0x14 | u8 | record audio (setting) |
| 0x15 | u8 | overwrite oldest recordings when full (setting) |
| 0x16 | u8 x2 | tag bytes |
| 0x18 | u32 | player status |
| 0x1c | 7 x 3 u32 | record time-slot schedule: per day a 96 slot mask of 15 minutes (the same coding as the night-vision schedule); all `0xFFFFFFFF` = record all day. `sdcard config --rec-start/--rec-end` sets the same window on all 7 days (**derived from static analysis, not verified on hardware**) |
| 0x70 | i32 | card capacity in **MiB** (binary megabytes); 0 = no card |
| 0x74 | i32 | free space in MiB |

A camera without a card reports `0 / 0`. Negative capacity values are never treated as a card.

### Recordings list

The list does not fit into one control record. It arrives in **reliable frames** (type 3, subtype word
`0x00030001`) that carry a control datagram; every frame must be acknowledged by the low 16 bits of its packet id.
The camera repeats the whole list with a new packet id until it is acknowledged, so the bridge acknowledges every
frame, reassembles the fragments per packet id and ignores repeats of a finished packet id.

```
type-3 record:  +0x08 channel (2) | +0x0c subtype 0x00030001 | +0x10 packet id | +0x14 datagram length
                +0x18 flag (1 = last) | +0x1c fragment offset | +0x20 data
                (the fragment at offset 0 starts with a u32 copy of the datagram length)
datagram:       u32 type | u32 class | u32 sub | u32 payload length | u32 flag | payload
list payload:   u32 count | u32 tag | u32 format | count x 108 byte entries
entry:          +0x00 name (NUL terminated, YYYY-MM-DD_HH-MM-SS.avi) | +0x48 index db path
                +0x60 u32 start | +0x64 u32 end | +0x68 u32 size in bytes
```

A long list arrives in several packs (separate datagrams, each re-sent until acknowledged) and a pack may itself span
several reliable frames. The bridge keeps collecting: the announced count is the one of the first header, packs are
merged by recording name (repeats are ignored) and the list is returned only when all announced entries are there. If
the time runs out first, the result is an error ("recordings list incomplete: only N of M entries arrived"), never a
silently short list. The entry count of one datagram is recomputed from its payload length when the header disagrees. Start and end are the camera's
**local wall clock** as seconds since 1970, without a time zone; the bridge prints them as naive local ISO strings
(`2026-12-09T08:20:14`) and never converts them. Files are AVI. A card that was just formatted lists nothing until the
first clip is closed. A camera that answers a list request only with the empty acknowledgement is reported as an empty
list when the card shows no used space. On a card with used space the missing list is an error, so a lost list never
looks like "0 recordings" (a clip that is being written already counts as used space).

`sdcard format` reports "verified" when, after the format was sent, the card reports all space free (free == size).
On a card that was already empty this holds at once, so it shows the card state, not that data was erased.

### Night-vision schedule (class 0x13)

The schedule is part of the 40 byte settings record (`0x13 / 1`, read and push; written with `0x13 / 2`): a u32 mode
at 0x14 (0 = not set, 2 = active) and three u32 words at 0x18 / 0x1c / 0x20 forming a 96 bit mask of 15 minute slots,
least significant bit first. A set bit means the IR LED is on in that slot. The schedule applies to every day. Example
from a real camera: `0x001FFFFF 0x00000000 0xFFFFE000` = on 19:15, off 05:15.

## Safety

- `sdcard format` is the only way to send the format record. It needs `--confirm-erase` **and** the typed word `ERASE`
  (or `--yes`), refuses without a card or with an unreadable status, sends the record exactly twice, and exits with 3
  if the card does not report all space free within the timeout. At library level `Conn.FormatSD` returns
  `ErrNotConfirmed` before building any packet unless `FormatOptions.ConfirmErase` is set.
- Only the documented sub commands can be built (0x0f/0, 1, 2, 4 and 0x13/2, each with its exact payload length); a
  test enumerates all class and sub combinations. Playback/delete (0x0f/3), download (6) and thumbnail (8) cannot be
  built.
- The sleep command stays blocked.

## Download

`sdcard download <name> [--out FILE] [--force] [--seconds N] [--dump-raw FILE]` saves a recording (read-only towards the
card). The request is class 0x0f sub 6 with `{name[0x64], u32 offset}`; the camera answers with ONE chunk per request,
a type 1 record of class 0x0f sub 7 `{name[0x64], u32 offset, u32 len, data[len]}` (896 data bytes for the first chunk).
The client asks for the next offset (`offset += len`) until the size from the recordings list is reached. The size
field inside the AVI header is an oversized placeholder and is not used. A chunk that does not arrive is asked for again
(three repeats); the download fails if the camera does not deliver (exit 1). The data goes to `<out>.part`; size and the
AVI header are checked before the file is renamed atomically, and a failed download leaves no file. An existing target
needs `--force`. With `--dump-raw` every received datagram is also written to a file.

## Thumbnails and playback

The thumbnail request (0x0f/8) is not implemented by the camera firmware tested: it never answers, so it is not
offered (`sdcard thumb` only records what arrives). `sdcard play <name> [--op play|goto|stop|pause|speed] [--arg N]
[--seconds N] [--dump-raw FILE]` records the playback replies for analysis; the delete operation cannot be built. Exit 1
means the camera delivered nothing.

## Reboot

`iwfcam-bridge reboot --ip CAMERA` sends control class 0x50 (sub 0, empty) twice, 200 ms apart; there is no reply. The
camera restarts and its UDP session port changes, so search again before the next command.

## Validation script for the unverified writes

Run it against a spare or test camera and report the results (accepted values, any camera reaction):

```sh
iwfcam-bridge sdcard status --ip CAMERA --json                  # baseline
iwfcam-bridge sdcard config --ip CAMERA --clip-minutes 3        # no-op write: same value as the baseline
iwfcam-bridge sdcard config --ip CAMERA --record-audio off      # then check status, then back
iwfcam-bridge sdcard config --ip CAMERA --record-audio on
iwfcam-bridge sdcard config --ip CAMERA --loop off              # and back on
iwfcam-bridge sdcard config --ip CAMERA --rec-mode event        # and back to the old mode
iwfcam-bridge sdcard config --ip CAMERA --rec-start 19:00 --rec-end 07:00   # then status: rec window; restore the old window
iwfcam-bridge ir show --ip CAMERA
iwfcam-bridge ir set --ip CAMERA --on 19:15 --off 05:15         # no-op write: same times as shown
iwfcam-bridge ir set --ip CAMERA --on 20:00 --off 06:00         # change, then restore the old times
iwfcam-bridge ir disable --ip CAMERA                            # mode 0, window kept; then ir enable (mode 2)
```

Exit code 3 on any of these means the camera acknowledged the write but reports other values.
