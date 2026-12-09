// This file holds the two allow-lists of the control protocol: the read
// requests and the settings writes the bridge may send. Everything else is
// refused before any datagram is built, so a command that is not listed here
// (sleep, Wi-Fi, password ...) cannot reach the camera. The sleep command
// (class 0x22, sub 5) is additionally blocked by IsBlocked. The one deliberate
// exception is the OTA trigger (class 0x1a, sub 3, see ota.go): it is
// allow-listed on purpose for the "ota" subcommand, which in this step is only
// ever exercised against the fakecam simulator (see docs/ota.md).
package protocol

import (
	"errors"
	"fmt"
)

// ReadKind names a status read request (or, for PushBattery, an unsolicited record).
type ReadKind int

// The allow-listed reads.
const (
	ReadPower        ReadKind = iota + 1 // 0x22/0
	ReadWifi                             // 0xe/2
	ReadDevice                           // 0x1a/0
	ReadSettings                         // 0x13/1
	ReadStreamParams                     // live request with mask 0, answered by 0/8
	ReadSDConfig                         // 0x0f/0, answered by a type 1 record of 120 bytes
	ReadSDFiles                          // 0x0f/2, answered by a reliable control datagram
	PushBattery                          // 0xd/9, sent by the camera only, cannot be requested
)

// String returns a short name for logs and errors.
func (k ReadKind) String() string {
	switch k {
	case ReadPower:
		return "power"
	case ReadWifi:
		return "wifi"
	case ReadDevice:
		return "device"
	case ReadSettings:
		return "settings"
	case ReadStreamParams:
		return "stream-params"
	case PushBattery:
		return "battery"
	case ReadSDConfig:
		return "sd-config"
	case ReadSDFiles:
		return "sd-files"
	}
	return fmt.Sprintf("read(%d)", int(k))
}

// Matches reports whether a received record (class, sub) is the answer or push
// that belongs to this kind.
func (k ReadKind) Matches(class, sub uint32) bool {
	switch k {
	case ReadPower:
		return class == classPower && sub == subPowerStatus
	case ReadWifi:
		return class == classWifi && sub == subWifi
	case ReadDevice:
		return class == classDevice && sub == 0
	case ReadSettings:
		return class == classSettings && sub == subSettings
	case ReadStreamParams:
		return IsStreamParams(class, sub)
	case PushBattery:
		return class == classBattery && sub == subBattery
	case ReadSDConfig:
		return class == classSD && sub == subSDRead
	case ReadSDFiles:
		return class == classSD && sub == subSDList
	}
	return false
}

// accepts reports whether a received control record answers this kind. It is
// Matches plus one rule: the SD kinds need a payload, because the camera also
// sends an EMPTY type 2 acknowledgement for the same class and sub, and that
// acknowledgement must never be mistaken for the data.
func (k ReadKind) accepts(r ControlRecord) bool {
	if !k.Matches(r.Class, r.Sub) {
		return false
	}
	if k == ReadSDConfig || k == ReadSDFiles {
		return len(r.Payload) > 0
	}
	return true
}

// ErrNotAllowed is returned for a command that is not on the allow-list.
var ErrNotAllowed = errors.New("command is not allow-listed")

// buildRead returns the record that requests kind, or ErrNotAllowed.
func buildRead(session uint32, k ReadKind) ([]byte, error) {
	switch k {
	case ReadPower:
		return BuildControl(session, classPower, subPowerStatus, nil), nil
	case ReadWifi:
		return BuildControl(session, classWifi, subWifi, nil), nil
	case ReadDevice:
		return BuildControl(session, classDevice, 0, nil), nil
	case ReadSettings:
		return BuildControl(session, classSettings, subSettings, nil), nil
	case ReadStreamParams:
		return BuildLive(session, 0), nil // mask 0 only reads the parameters
	case ReadSDConfig:
		return buildGuarded(session, classSD, subSDRead, nil, false)
	case ReadSDFiles:
		return buildGuarded(session, classSD, subSDList, nil, false)
	}
	return nil, fmt.Errorf("%w: read %v", ErrNotAllowed, k)
}

// Classes of the settings writes.
const (
	classVideoFlip   = 0x08 // sub 1 flip, sub 2 mirror (toggles)
	classBrightness  = 0x06 // value in the sub field
	classContrast    = 0x07 // value in the sub field
	subNightOn       = 3
	subNightOff      = 4
	subStatusLED     = 5
	subFlip          = 1
	subMirror        = 2
	maxSettingsValue = 100
)

// Cmd is one allow-listed settings write. Create it with the constructors below;
// BuildSetting re-validates it against the allow-list.
type Cmd struct {
	Name       string // for messages, e.g. "night vision"
	Class, Sub uint32
	Payload    []byte
	// Idempotent commands may be resent when no acknowledgement arrived;
	// toggles (flip, mirror) must never be resent.
	Idempotent bool
}

// ledPayload returns the 12 byte payload of the status LED command: ff00 VV00
// ff000000 00000000 with VV = 1 for off and 0 for on.
func ledPayload(off bool) []byte {
	p := []byte{0xff, 0x00, 0x00, 0x00, 0xff, 0x00, 0x00, 0x00, 0, 0, 0, 0}
	if off {
		p[2] = 1
	}
	return p
}

// NightVision switches the IR LED (night vision) on or off.
func NightVision(on bool) Cmd {
	sub := uint32(subNightOff)
	if on {
		sub = subNightOn
	}
	return Cmd{Name: "night vision", Class: classSettings, Sub: sub, Idempotent: true}
}

// StatusLED switches the status LED on or off.
func StatusLED(on bool) Cmd {
	return Cmd{Name: "status led", Class: classSettings, Sub: subStatusLED, Payload: ledPayload(!on), Idempotent: true}
}

// Brightness sets the brightness (0..100); the value travels in the sub field.
func Brightness(v int) (Cmd, error) {
	if v < 0 || v > maxSettingsValue {
		return Cmd{}, fmt.Errorf("brightness %d out of range 0..100", v)
	}
	return Cmd{Name: "brightness", Class: classBrightness, Sub: uint32(v), Idempotent: true}, nil
}

// Contrast sets the contrast (0..100); the value travels in the sub field.
func Contrast(v int) (Cmd, error) {
	if v < 0 || v > maxSettingsValue {
		return Cmd{}, fmt.Errorf("contrast %d out of range 0..100", v)
	}
	return Cmd{Name: "contrast", Class: classContrast, Sub: uint32(v), Idempotent: true}, nil
}

// ToggleFlip flips the picture vertically; the state is not readable.
func ToggleFlip() Cmd { return Cmd{Name: "flip", Class: classVideoFlip, Sub: subFlip} }

// ToggleMirror mirrors the picture horizontally; the state is not readable.
func ToggleMirror() Cmd { return Cmd{Name: "mirror", Class: classVideoFlip, Sub: subMirror} }

// IsBlocked reports commands that must never be sent, whatever the allow-list
// says (second, independent guard): the sleep command 0x22/5.
func IsBlocked(class, sub uint32) bool {
	return class == classPower && sub == subPowerSleep
}

// IsAllowedWrite is the allow-list of settings writes with the exact payload
// each one carries.
func IsAllowedWrite(class, sub uint32, payload []byte) bool {
	if IsBlocked(class, sub) {
		return false
	}
	switch {
	case class == classSettings && (sub == subNightOn || sub == subNightOff):
		return len(payload) == 0
	case class == classSettings && sub == subStatusLED:
		return string(payload) == string(ledPayload(true)) || string(payload) == string(ledPayload(false))
	case class == classVideoFlip && (sub == subFlip || sub == subMirror):
		return len(payload) == 0
	case class == classBrightness || class == classContrast:
		return sub <= maxSettingsValue && len(payload) == 0
	case class == classDevice && sub == subOTATrigger:
		// Content (the URL) is caller-supplied and checked by OTATrigger
		// itself; only the fixed payload length is validated here.
		return len(payload) == otaPayloadLen
	}
	return false
}

// BuildSetting returns the record for an allow-listed settings write and
// ErrNotAllowed for everything else. It is the only way to build a write.
func BuildSetting(session uint32, c Cmd) ([]byte, error) {
	if !IsAllowedWrite(c.Class, c.Sub, c.Payload) {
		return nil, fmt.Errorf("%w: %#x/%d", ErrNotAllowed, c.Class, c.Sub)
	}
	return BuildControl(session, c.Class, c.Sub, c.Payload), nil
}
