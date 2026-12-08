// This file adds the OTA trigger to the control-message infrastructure of
// settings.go: control class 0x1a sub 3, which hands the camera a download
// URL. The camera then fetches and verifies the firmware package itself over
// its own HTTP client; the firmware bytes are never sent over this session
// and the bridge never sees the download outcome over the protocol (the real
// firmware does not report it back here - this is a one-way trigger).
//
// Layout and limits (payload of 0xcc bytes): byte 0 is the opcode (0x01 =
// start the download, 0x00 would be a status poll), bytes 1..3 are reserved
// zero, the URL follows as NUL-terminated ASCII at offset 4 in a field of 0x98
// bytes (including the NUL), the rest is zero. Only camera firmware builds that
// implement URL-based OTA act on it; others merely acknowledge the command.
// It was never confirmed against real hardware (see docs/ota.md).
package protocol

import "fmt"

// Constants of the OTA trigger (class 0x1a, the same class as the device info
// read in status.go, sub 3).
const (
	subOTATrigger  = 3    // class classDevice, sub 3: URL-based self-download trigger
	otaPayloadLen  = 0xcc // total payload length of the 0x1a/3 record
	otaURLOffset   = 4    // the URL starts after the opcode byte and 3 reserved bytes
	otaURLFieldLen = 0x98 // size of the URL field (incl. the terminating NUL)
	otaOpStart     = 0x01 // payload byte 0: start the download (0x00 = status poll)
)

// ErrOTAURLTooLong is returned when the firmware URL does not fit the URL
// field of the OTA trigger (otaURLFieldLen bytes, including the terminating
// NUL byte).
var ErrOTAURLTooLong = fmt.Errorf(
	"OTA URL too long: the field holds at most %d bytes including the terminating NUL", otaURLFieldLen-1)

// OTATrigger returns the OTA trigger write: on acknowledgement the camera
// starts downloading url over its own HTTP client and applies the package
// after its own verification (header-CRC32, body-CRC32,
// size checks - see docs/ota.md). Step 1 of task 081 only ever points this at
// a fakecam simulator; it must never be sent to real hardware.
func OTATrigger(url string) (Cmd, error) {
	if len(url)+1 > otaURLFieldLen {
		return Cmd{}, ErrOTAURLTooLong
	}
	p := make([]byte, otaPayloadLen)
	p[0] = otaOpStart           // bytes 1..3 stay zero (reserved)
	copy(p[otaURLOffset:], url) // the zero-filled buffer NUL-terminates and pads the rest
	return Cmd{Name: "ota trigger", Class: classDevice, Sub: subOTATrigger, Payload: p}, nil
}
