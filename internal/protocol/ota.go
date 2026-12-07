// This file adds the OTA trigger to the control-message infrastructure of
// settings.go: control class 0x1a sub 3, which hands the camera a download
// URL. The camera then fetches and verifies the firmware package itself over
// its own HTTP client; the firmware bytes are never sent over this session
// and the bridge never sees the download outcome over the protocol (the real
// firmware does not report it back here - this is a one-way trigger).
//
// Layout and limits are reconstructed from static firmware analysis (task
// 080, see ~/apk-analysis/iwfcam/notes/90-ota-patch.md and docs/ota.md in this
// repository); it was never confirmed against real hardware. Only the overall
// payload size (~0xcc bytes) and the URL field size (up to ~0x98 bytes) are
// documented from the static analysis; the exact split between the URL field
// and the trailing bytes is this file's own assumption (see docs/ota.md):
// the URL occupies the whole 0x98 byte field at the start of the payload,
// NUL-terminated and zero-padded, and the remaining bytes of the 0xcc byte
// payload are zero-filled (the device does not need id/UPKType/CurrVer for a
// self-constructed trigger, see the notes referenced above).
package protocol

import "fmt"

// Constants of the OTA trigger (class 0x1a, the same class as the device info
// read in status.go, sub 3).
const (
	subOTATrigger  = 3    // class classDevice, sub 3: URL-based self-download trigger
	otaPayloadLen  = 0xcc // total payload length of the 0x1a/3 record
	otaURLFieldLen = 0x98 // size of the URL field, NUL-terminated, at payload offset 0
)

// ErrOTAURLTooLong is returned when the firmware URL does not fit the URL
// field of the OTA trigger (otaURLFieldLen bytes, including the terminating
// NUL byte).
var ErrOTAURLTooLong = fmt.Errorf(
	"OTA URL too long: the field holds at most %d bytes including the terminating NUL", otaURLFieldLen-1)

// OTATrigger returns the OTA trigger write: on acknowledgement the camera
// starts downloading url over its own HTTP client and applies the package
// after its own verification (pack-header checks, header-CRC32, body-CRC32,
// size checks - see docs/ota.md). Step 1 of task 081 only ever points this at
// a fakecam simulator; it must never be sent to real hardware.
func OTATrigger(url string) (Cmd, error) {
	if len(url)+1 > otaURLFieldLen {
		return Cmd{}, ErrOTAURLTooLong
	}
	p := make([]byte, otaPayloadLen)
	copy(p, url) // the zero-filled buffer NUL-terminates and pads the rest
	return Cmd{Name: "ota trigger", Class: classDevice, Sub: subOTATrigger, Payload: p}, nil
}
