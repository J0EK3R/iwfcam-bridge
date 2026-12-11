# Camera protocol (LAN)

Facts about the UDP protocol the bridge speaks with an iWFCam camera. Everything here happens inside
the local network; no vendor server is involved. All integers are little endian unless marked **BE**
(network byte order). Offsets are absolute offsets inside the datagram or record (byte 0 = first magic byte).

## Ports

| Port | Use |
|---|---|
| UDP 10104 | Search service. The camera answers search requests sent to this port (unicast or broadcast). |
| UDP 17900 | Device info service (see below). |
| UDP, announced in the search reply | Session service (login, control, media). The port changes whenever the camera restarts, so a search is done before every login. |

The camera sends its replies to the source address and port of the request, so the client can use an
ordinary ephemeral source port. The tested camera had no open TCP port.

## Search

Request, 20 bytes, sent to `<camera>:10104` (or `255.255.255.255:10104`) every 500 ms until answered:

```
00 "1TEG" | 04 u16 0x000b | 06 u16 12 | 08 u32 1 | 0c u32 0 | 10 u32 0
```

Reply, 76 bytes (cmd 0x000c, payload 0x44); the first item starts at 0x10 and is 60 bytes long (68 when the
byte at item +0x3b is non-zero):

| Item offset | Field |
|---|---|
| +0x00 u32 | format version (0x200 on the tested camera) |
| +0x04 u32 | id 1 (0 while the camera never contacted a vendor server) |
| +0x08 u32 | id 2 (may stay non-zero from earlier online use) |
| +0x0c u32, +0x10 u16 | public address and port as seen by a server (0 when offline) |
| +0x12 u16 BE | **UDP port of the session service** |
| +0x14 u32 | camera LAN IPv4 address |
| +0x18 char[32] | UID, NUL terminated |
| +0x38 u16 BE | second port (advertised HTTP port; closed on the tested camera) |
| +0x3a u8 | password hash level (valid when version >= 0x100) |

## Device info (UDP 17900)

A second discovery service answers without any login. Request, 8 bytes, to `<camera>:17900` or the broadcast
address: `00 00 <seq> 03 08 00 00 00`. The reply is 240 bytes:

| Offset | Field |
|---|---|
| 0x00 u8, 0x02 u8, 0x04 u32 | type 5, the request's sequence number, length 0xf0 |
| 0x14, 0x18, 0x20 | IPv4 address, netmask, gateway |
| 0x24 | MAC address (6 bytes) |
| 0x2c | firmware string (e.g. `1.5.12 A BH&C`, may end with a comma) |
| 0xbc char[32] | UID |

The rest of the record (names of vendor servers and a credential-like field) is not used: the bridge never reads,
shows or logs it.

## Login

Request, 48 bytes, sent to the session port; resent every second up to three times:

```
00 "1TEG" | 04 u16 0x000d | 06 u16 40
08 u32 0 | 0c u32 id 1 | 10 u32 id 2          ids copied from the search reply
14 u32 0  | 18 u16 0                           public address and port: unused on the LAN
1a u16 BE local UDP port | 1c u32 local IPv4   where the camera sends the media
20 char[16] password                           plain or hashed, NUL padded
```

Response (cmd 0x000e, 92 bytes): result at 0x14 (`0` ok, `1` ids/address rejected, `2` all 8 session slots
in use, `3` wrong password) and the session id (1..8) at 0x18. The session id is the first field of every
session record. There is no challenge and no encryption.

### Password forms

The 16-byte field holds either the password as plain text (at most 15 bytes) or its hashed form:
a TAB (`0x09`) followed by the lower-case hex of `((RSHash & 0xFFFF) << 32) | JSHash`; the empty password
is `"\t0"`. All arithmetic is 32 bit with wrap-around.

```
RSHash: a = 0xF8C9; h = 0;          for each byte c: h = h*a + c; a = a*0x5C6B7
JSHash: h = 0x4E67C6A7;             for each byte c: h ^= (h<<5) + c + (h>>2)
```

| Password | Field text |
|---|---|
| `8888` | `\t9e8040834b3a` |
| (empty) | `\t0` |
| `admin` | `\t355762e276c5` |
| `123456` | `\t9dd9ecfba905` |
| `Esn8110!@#$` | `\ta922206711a3` |

The tested camera accepts the hashed form of its password (the factory default is `8888`) and rejected a
wrong password with result 3. The bridge sends the hashed form first and falls back to plain text once. Without a configured password it
repeats this for `8888` and then for the empty password.

## Session records ("2TEG")

After the login every datagram consists of one or more records back to back:

```
00 "2TEG" | 04 u16 type | 06 u16 length of the rest (record size = 8 + length)
```

| Type | Meaning |
|---|---|
| 1 | control command (client to camera, also camera originated) |
| 2 | answer to a control command |
| 3 | media: video fragment or audio packet |
| 4 | acknowledgement and retransmit request (client to camera) |

An answer to a command is a type 2 record, but status reads are answered with type 1 or 2: match them by class and
sub, not by type. Unsolicited type 1 records also arrive: the battery record (0xd / 9, about every 2 s) and the
settings record (0x13 / 1, after every 0x13 command and after the login).

### Control commands (type 1)

```
08 u32 session | 0c u32 class | 10 u32 sub | 14 u32 n (payload length) | 18 u32 0 | 1c payload[n]
```

| Command | class / sub | Payload |
|---|---|---|
| Live on/off | 0 / 1 | `u32 channel (0)`, `u32 mask`: bit 0 video, bit 1 audio, 0 = stop |
| Heartbeat | 2 / 0 | `u32 0`, `u16 counter`, `u16 0` |
| Logout | 3 / 1 | none; sent twice after the live-off request when a session ends |
| Time sync | 0x15 / 2 | eight u32: year, month, day, hour, minute, second (local time), unix time, 0 |
| Night vision on / off | 0x13 / 3, 0x13 / 4 | none |
| Status LED | 0x13 / 5 | 12 bytes `ff00 VV00 ff000000 00000000`, VV = 1 off, 0 on |
| Flip / mirror (**toggles**) | 0x8 / 1, 0x8 / 2 | none; the state is not readable |
| Brightness / contrast | 0x6 / v, 0x7 / v | none; the value 0..100 is the sub command itself |
| Read power, Wi-Fi, device, settings | 0x22 / 0, 0xe / 2, 0x1a / 0, 0x13 / 1 | none |
| SD card status / list | 0x0f / 0, 0x0f / 2 | none; see [sdcard.md](sdcard.md) |
| SD record settings, format | 0x0f / 1 (120 bytes), 0x0f / 4 (none, sent twice) | see [sdcard.md](sdcard.md) |
| Night-vision schedule | 0x13 / 2 | 40 bytes, see [sdcard.md](sdcard.md) |

The camera has no setting for the resolution that has an effect, and the bridge never sends the sleep command (0x22 / 5).

**Acknowledgement.** A settings write is acknowledged by an empty type 2 record of the request's class (sub 0, no
payload); one send is enough on the LAN. Heartbeats are answered the same way (class 2) and must not be taken for an
acknowledgement of another command.

**Logout and session slots.** The camera has 8 session slots. A session ends cleanly with the live-off request
(mask 0) followed by the logout, both sent twice; without the logout the slot stays occupied until the camera times
it out.

**Stream parameters.** Every live request is answered with the parameter record of class 0 and sub `8 | mask`
(0x08 .. 0x0b); never test for a single sub value. Offsets: 0x10 u32 width, 0x14 u32 height, 0x1c u32 brightness
(0..100), 0x20 u32 contrast (0..100). A live request with mask 0 is answered with sub 8, so brightness and contrast
can be read without a stream; **do not send it in the session that is streaming, it stops the stream.**

**Status records** (offsets inside the payload, after the 28 byte record header; longer payloads are fine):

| Record | class / sub | Fields |
|---|---|---|
| Power | 0x22 / 0 | u8 percent at 2, u16 millivolt at 4, u16 idle seconds at 6, u32 flags at 8 (bit 0 sleep mode enabled) |
| Wi-Fi | 0xe / 2 | u32 bits at 0 (bit 0 connected), u32 entry count at 8, entries of 36 bytes from 12: signal percent at +0x22, connected flag (1) at +0x23. The first 32 bytes of an entry are a network name and are never read. |
| Device | 0x1a / 0 | hardware version bytes at 0x3c, firmware version bytes at 0x40, each as a dotted quad |
| Settings | 0x13 / 1 | u16 IR LEDs at 8 (non-zero = night vision on), u32 flags at 0xc (bit 0x10 set = status LED off), u32 schedule mode at 0x14, three u32 schedule mask words at 0x18 (40 byte record) |
| SD card | 0x0f / 0 | 120 byte record: recording status, record settings, capacity and free space in MiB; see [sdcard.md](sdcard.md) |
| Battery push | 0xd / 9 | u32 report type at 8 (16), u32 at 0xc: percent in bits 0-7, charging in bit 8, u32 millivolt at 0x10 |

### Control over reliable frames (type 3, subtype word 0x00030001)

Replies that do not fit into one control record (the SD recordings list) are carried by type 3 records whose u32 at 0x0c is
`0x00030001` and whose u32 at 0x08 is the session id of the connection; each such frame is acknowledged by the low 16 bits of its pktid (u32 at 0x10;
the high 16 bits are the fragment index). Layout and
reassembly: [sdcard.md](sdcard.md).

### Video fragments (type 3, subtype 0)

```
08 u32 session | 0c u16 1 | 0e u16 subtype (0 = video)
10 u16 frame id | 12 u16 fragment index | 14 u32 chunk length (1032 except for the last fragment)
fragment 0:  18..27 frame header (not counted in the chunk length), data from 0x28
             +0 u32 frame length incl. trailer | +4 u32 fragment count
             +8 u16 width | +a u16 height | +c u32 camera timestamp in ms
other fragments: data from 0x18
```

A frame has at most 2048 fragments and at most 0x204000 bytes. For MJPEG cameras the frame is a baseline
JPEG (`FF D8 ... FF D9`, 4:2:2, standard Huffman tables, `FF` fill bytes between header segments) followed by a
5-byte trailer: one pad byte and the JPEG length as u32. The frame id counter is shared with audio.

### Audio packets (type 3, subtype 1)

```
10 u32 id | 14 u32 length (516) | 18 u32 camera timestamp in ms | 1c data
```

The data is one IMA-ADPCM block of 516 bytes: a 4-byte header (`int16 predictor`, `u8 step index`, `u8 0`)
followed by 512 bytes with two 4-bit codes each, low nibble first. A block decodes to 1025 samples
(the predictor plus 1024 codes), 8 kHz mono, i.e. about 7.8 blocks per second. A value of 2 in the u16 at 0x0c
(or subtype 2) marks Opus audio, which the bridge does not support.

### Acknowledgements (type 4)

```
08 u32 session | 0c u8 counter | 0d,0e 0 | 0f u8 item count | 10 items of 8 bytes
item for a complete frame: 01 02 00 00 | u16 frame id | ff ff
```

The client sends an acknowledgement for every completed frame (video and audio). On the tested camera the
stream also ran for 20 s without acknowledgements on a loss-free network; the bridge sends them anyway.

A fragment that is still missing can be requested again with a NAK item in the same record layout:

```
item for a missing fragment: 00 00 00 00 | u16 frame id | u16 fragment index
```

The bridge requests a gap when the frame saw no new fragment for 10 ms (reordering), at most 3 times per fragment
40 ms apart, only for frames younger than 500 ms and at most 64 fragments per record, checked every 20 ms
(`--nak` switches it on; it is off by default). On the two tested cameras the requests made no measurable difference to the share of dropped frames over 60 s
(1 to 8 %, with and without NAK in the same range), so the camera presumably ignores them. A frame that cannot be completed is dropped; a frame that completes after a newer
frame was delivered is not delivered any more.

## Timing

| What | Interval |
|---|---|
| Search request | every 500 ms |
| NAK check | every 20 ms while streaming |
| Login request | every 1 s, three tries |
| Heartbeat | every 2 s |
| Live request | once after login; repeated every 6 s while no video arrives |
| Silence | no record for 10 s ends the session; the bridge searches again and re-logs in |

## Observed behaviour of the tested camera

- Model family with UID prefix `BH1`, MJPEG 640x480, about 14 frames per second (20 nominal), frames of
  13-28 kB, about 2.3 Mbit/s, about 300 records per second.
- The session port changed after every camera restart (several different values were seen), so the search must be
  repeated for every login.
- The camera keeps answering searches only when its sleep mode is disabled in the camera's own settings. A sleeping camera
  cannot be woken over the LAN.
- With the camera's internet access blocked at the router, search, login and streaming work unchanged.
- At most 8 sessions can be open at the same time; a client that disappears without the live-off request and the
  logout occupies its slot until the camera times it out.
