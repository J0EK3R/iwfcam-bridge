// This file decodes the status records of a logged-in session: the answers to
// the allow-listed read requests (power, Wi-Fi, device info, settings, stream
// parameters) and the unsolicited battery record. All parsers take the control
// payload (the bytes after the 28 byte record header), tolerate trailing bytes
// and return ErrShortPacket for truncated data. The Wi-Fi parser only reads
// numbers: the network names inside the record are never touched.
package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Classes and sub commands of the status records.
const (
	classStreamAnswer = 0x00 // stream parameters: class 0, sub 8 | mask
	classBattery      = 0x0d // unsolicited battery record, sub 9
	subBattery        = 9
	classWifi         = 0x0e // Wi-Fi status, sub 2
	subWifi           = 2
	classSettings     = 0x13 // device settings, sub 1 (read and push)
	subSettings       = 1
	classDevice       = 0x1a // hardware and firmware version, sub 0
	classPower        = 0x22 // power status, sub 0 (sub 5 = sleep, never sent)
	subPowerStatus    = 0
	subPowerSleep     = 5
)

// batteryReportType is the value of the report type field of a battery record.
const batteryReportType = 16

// ErrNotBattery is returned for a 0xd/9 record that is not a battery report.
var ErrNotBattery = errors.New("not a battery report")

// IsStreamParams reports whether class and sub identify the stream parameter
// answer: class 0 and sub 8 | mask (0x08 .. 0x0b). Never compare with a single
// value, the low bits echo the requested media mask.
func IsStreamParams(class, sub uint32) bool {
	return class == classStreamAnswer && sub >= 8 && sub <= 0x0b
}

// Power is the decoded power status (class 0x22, sub 0).
type Power struct {
	Percent     *int // battery percent, nil when out of range
	Millivolt   int
	IdleSeconds int  // idle time before the camera goes to sleep
	SleepMode   bool // sleep mode enabled
}

// ParsePower decodes the power status: u8 percent at 2, u16 millivolt at 4,
// u16 idle seconds at 6, u32 flags at 8 (bit 0 = sleep mode enabled).
func ParsePower(p []byte) (Power, error) {
	if len(p) < 16 {
		return Power{}, ErrShortPacket
	}
	return Power{
		Percent:     percentOrNil(int(p[2])),
		Millivolt:   int(binary.LittleEndian.Uint16(p[4:])),
		IdleSeconds: int(binary.LittleEndian.Uint16(p[6:])),
		SleepMode:   binary.LittleEndian.Uint32(p[8:])&1 != 0,
	}, nil
}

// Wifi is the decoded Wi-Fi status (class 0xe, sub 2); numbers only.
type Wifi struct {
	Connected     bool
	SignalPercent *int // signal of the connected network, nil when unknown
}

// wifiEntryLen is the size of one scan entry; the first 32 bytes hold the
// network name and must never be read.
const (
	wifiHeaderLen  = 12
	wifiEntryLen   = 36
	wifiSignalOff  = 0x22 // signal percent inside an entry
	wifiConnectOff = 0x23 // 1 = this entry is the connected network
)

// ParseWifi decodes the Wi-Fi status: u32 bits at 0 (bit 0 = connected), u32
// entry count at 8, entries of 36 bytes from 12. The signal is the strongest
// value of the entries flagged as connected. Only the two numeric bytes of
// an entry are read.
func ParseWifi(p []byte) (Wifi, error) {
	if len(p) < wifiHeaderLen {
		return Wifi{}, ErrShortPacket
	}
	w := Wifi{Connected: binary.LittleEndian.Uint32(p[0:])&1 != 0}
	declared := int(binary.LittleEndian.Uint32(p[8:]))
	entries := min(declared, (len(p)-wifiHeaderLen)/wifiEntryLen)
	for i := 0; i < entries; i++ {
		base := wifiHeaderLen + i*wifiEntryLen
		sig := int(p[base+wifiSignalOff])
		if p[base+wifiConnectOff] == 1 && sig <= 100 && (w.SignalPercent == nil || sig > *w.SignalPercent) {
			w.SignalPercent = &sig
		}
	}
	return w, nil
}

// Device is the decoded device info (class 0x1a, sub 0).
type Device struct {
	Hardware, Firmware string // dotted versions, e.g. "1.5.12.0"
}

// ParseDevice decodes the device info: hardware version bytes at 0x3c,
// firmware version bytes at 0x40, each shown as a dotted quad.
func ParseDevice(p []byte) (Device, error) {
	if len(p) < 0x44 {
		return Device{}, ErrShortPacket
	}
	dotted := func(b []byte) string { return fmt.Sprintf("%d.%d.%d.%d", b[0], b[1], b[2], b[3]) }
	return Device{Hardware: dotted(p[0x3c:0x40]), Firmware: dotted(p[0x40:0x44])}, nil
}

// settingsLEDOffFlag is the bit of the settings flags that is set while the
// status LED is switched off.
const settingsLEDOffFlag = 0x10

// Settings is the decoded settings record (class 0x13, sub 1).
type Settings struct {
	NightVision bool // IR LED on
	StatusLED   bool // status LED on
}

// ParseSettings decodes the settings record: u16 IR LED at 8 (non-zero = night
// vision on) and u32 flags at 0xc (bit 0x10 set = status LED off).
func ParseSettings(p []byte) (Settings, error) {
	if len(p) < 0x10 {
		return Settings{}, ErrShortPacket
	}
	return Settings{
		NightVision: binary.LittleEndian.Uint16(p[8:]) != 0,
		StatusLED:   binary.LittleEndian.Uint32(p[0xc:])&settingsLEDOffFlag == 0,
	}, nil
}

// StreamParams is the decoded stream parameter answer (class 0, sub 8 | mask).
type StreamParams struct {
	Brightness, Contrast *int // nil when out of range
}

// ParseStreamParams decodes u32 brightness at 0x1c and u32 contrast at 0x20
// (valid 0..100). Width and height (0x10, 0x14) are ignored: the camera
// ignores resolution requests.
func ParseStreamParams(p []byte) (StreamParams, error) {
	if len(p) < 0x24 {
		return StreamParams{}, ErrShortPacket
	}
	return StreamParams{
		Brightness: percentOrNil(int(binary.LittleEndian.Uint32(p[0x1c:]))),
		Contrast:   percentOrNil(int(binary.LittleEndian.Uint32(p[0x20:]))),
	}, nil
}

// Battery is the decoded unsolicited battery record (class 0xd, sub 9).
type Battery struct {
	Percent   int
	Charging  bool
	Millivolt int
}

// ParseBattery decodes the battery record: u32 report type at 8 (must be 16),
// u32 value at 0xc (bits 0-7 percent, bit 8 charging), u32 millivolt at 0x10.
func ParseBattery(p []byte) (Battery, error) {
	if len(p) < 0x14 {
		return Battery{}, ErrShortPacket
	}
	if binary.LittleEndian.Uint32(p[8:]) != batteryReportType {
		return Battery{}, ErrNotBattery
	}
	v := binary.LittleEndian.Uint32(p[0xc:])
	return Battery{
		Percent:   int(v & 0xff),
		Charging:  v&0x100 != 0,
		Millivolt: int(binary.LittleEndian.Uint32(p[0x10:])),
	}, nil
}

// percentOrNil returns a pointer to v when it is within 0..100, else nil.
func percentOrNil(v int) *int {
	if v < 0 || v > 100 {
		return nil
	}
	return &v
}
